package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/kingzion24/ozymandis/internal/account"
	"github.com/kingzion24/ozymandis/internal/app"
	"github.com/kingzion24/ozymandis/internal/identity"
	"github.com/kingzion24/ozymandis/internal/notify"
	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

// Apps is the workload lifecycle this server drives.
//
// An interface rather than the concrete service so the dashboard can be tested
// without a database. It is defined here, at the consumer, which keeps the app
// package free of knowledge about who calls it.
type Apps interface {
	List(ctx context.Context, ownerID string) ([]app.App, error)
	Count(ctx context.Context, ownerID string) (int64, error)
	Get(ctx context.Context, ownerID, name string) (app.App, error)
	Create(ctx context.Context, ownerID string, in app.CreateInput) (app.App, error)
	Scale(ctx context.Context, ownerID, name string, replicas int32) (app.App, error)
	Redeploy(ctx context.Context, ownerID, name string) error
	Rollback(ctx context.Context, ownerID, name string, target uuid.UUID) (app.Deployment, error)
	Delete(ctx context.Context, ownerID, name string) error
	Deployments(ctx context.Context, ownerID string, appID uuid.UUID, limit int32) ([]app.Deployment, error)

	// DeployActivity is deploys per day for the overview chart, with every day
	// in the window present whether or not it had any.
	DeployActivity(ctx context.Context, ownerID string, days int) (app.DeployActivity, error)

	// Storage. Attaching holds the app to one replica and makes its deploys
	// recreate rather than roll; the service refuses what it cannot honour.
	AttachVolume(ctx context.Context, ownerID, appName string, in app.VolumeInput) (app.Volume, error)
	ResizeVolume(ctx context.Context, ownerID, appName, volumeName string, sizeBytes int64) error
	DeleteVolume(ctx context.Context, ownerID, appName, volumeName string, detach bool) error

	// Environment. A secret's value never comes back out — SetVariable is how
	// it is replaced, and there is no read path for it by design.
	SetVariable(ctx context.Context, ownerID, appName string, in app.VariableInput) error
	DeleteVariable(ctx context.Context, ownerID, appName, key string) error

	// SetHealth points the readiness probe at a path, and optionally lets the
	// same path restart the container.
	SetHealth(ctx context.Context, ownerID, name, healthPath string, liveness bool) error
	SetCommand(ctx context.Context, ownerID, name, command string) error

	// SetResources sets an app's cpu/memory request and limit. Empty clears a
	// field back to the namespace default.
	SetResources(ctx context.Context, ownerID, name, cpuRequest, cpuLimit, memoryRequest, memoryLimit string) (app.App, error)

	// SetReleaseCommand is what runs against a new image before traffic moves
	// to it. Not applied on save, unlike the others here: it is an instruction
	// for the next deploy, and running it when somebody typed it into a form
	// would execute a migration at the moment of configuring one.
	SetReleaseCommand(ctx context.Context, ownerID, name, command string) error

	// Links are the dependencies between apps, recorded when a variable naming
	// another app is written — the only moment a sealed value is readable.
	Links(ctx context.Context, ownerID string) ([]app.Link, error)
	RecentActivity(ctx context.Context, ownerID string, limit int32) ([]app.Activity, error)

	// Projects are the canvases apps are drawn on. Project and Projects both
	// create the default one when a team has none, so no caller has to decide
	// whether a team has been set up yet.
	Projects(ctx context.Context, ownerID string) ([]app.Project, error)
	Project(ctx context.Context, ownerID, slug string) (app.Project, error)
	ProjectByID(ctx context.Context, ownerID string, id uuid.UUID) (app.Project, error)
	CreateProject(ctx context.Context, ownerID, name string) (app.Project, error)
	ListInProject(ctx context.Context, ownerID string, projectID uuid.UUID) ([]app.App, error)
	MoveApp(ctx context.Context, ownerID, appName, slug string) error

	// SetPosition and ClearPositions are the canvas arrangement, which belongs
	// to the team rather than to whoever last dragged something.
	SetPosition(ctx context.Context, ownerID, name string, x, y int32) error
	ClearPositions(ctx context.Context, ownerID string, projectID uuid.UUID) error
}

// Pushes is the deploy-on-push surface.
type Pushes interface {
	// SetAutoDeploy turns it on or off, returning a freshly minted webhook
	// secret when switching on and empty otherwise. The secret is returned once
	// and never readable again — only its sealed form is stored.
	SetAutoDeploy(ctx context.Context, ownerID, name string, on bool) (secret string, err error)

	// GenerateDeployKey mints a key pair and returns the public half.
	GenerateDeployKey(ctx context.Context, ownerID, name string) (app.DeployKey, error)
}

// Accounts is the sign-in surface's view of the account service.
//
// An interface rather than the concrete service, for the same reason Apps is
// one: the sign-in page has to be testable without a database, and this package
// has no business knowing how a person is stored.
type Accounts interface {
	// Authenticate resolves a username and password to a person. Every way of
	// failing comes back as account.ErrBadCredentials, so the form cannot be
	// used to discover which names exist.
	Authenticate(ctx context.Context, username, password string) (account.User, error)

	// CreateUser adds somebody who can sign in. Superuser-only, checked there
	// against the database rather than against anything the session carries.
	CreateUser(
		ctx context.Context, actor uuid.UUID, username, password, displayName string, superuser bool,
	) (account.User, error)

	// ListUsers is what the people page shows. Superuser-only.
	ListUsers(ctx context.Context, actor uuid.UUID) ([]account.User, error)

	// SetPassword changes a password. Anyone may change their own; changing
	// somebody else's requires being a superuser.
	SetPassword(ctx context.Context, actor, target uuid.UUID, password string) error

	// DeleteUser removes a person, their sessions and their memberships.
	DeleteUser(ctx context.Context, actor, target uuid.UUID) error

	// User reads one person. It is what the chrome names in the sidebar and what
	// gates the people page — read per request rather than carried in the
	// session, so authority taken away takes effect on the next click rather
	// than at the next sign-in.
	User(ctx context.Context, id uuid.UUID) (account.User, error)

	// TeamsFor lists the teams a person may act as.
	TeamsFor(ctx context.Context, userID uuid.UUID) ([]account.Membership, error)

	// BootstrapOwner gives someone with no team one to act as, handing the
	// first of them the team the install was already running as.
	BootstrapOwner(ctx context.Context, teamID, teamName string, user account.User) error

	// CreateSession opens a session onto a team, returning the token for the
	// cookie. Membership is verified there, not trusted from here.
	CreateSession(
		ctx context.Context, userID uuid.UUID, teamID, userAgent, ip string, ttl time.Duration,
	) (string, error)

	// ResolveSession returns the session a token stands for. It is how sign-out
	// everywhere learns whose sessions to end: from the cookie, never from
	// anything the request says about itself.
	ResolveSession(ctx context.Context, raw string) (account.Session, error)

	// SwitchTeam points a session at another team. Membership is verified there,
	// against the session's own user rather than against anything the request
	// supplied, which is what makes a crafted team id switch into nothing.
	SwitchTeam(ctx context.Context, sessionID uuid.UUID, teamID string) error

	// RevokeSession ends one session — sign-out on this browser.
	RevokeSession(ctx context.Context, raw string) error

	// RevokeAllSessions ends every session a person holds, which is the only
	// answer to a cookie that has been copied off a machine.
	RevokeAllSessions(ctx context.Context, userID uuid.UUID) error

	// ListMembers is what the people page shows for a team. Scoped by team, and
	// the team comes from the caller's session rather than from the request.
	ListMembers(ctx context.Context, teamID string) ([]account.Member, error)

	// SetRole and RemoveMember change who may do what. Both check the actor's
	// own authority and refuse to leave the team without an owner.
	SetRole(ctx context.Context, actor uuid.UUID, teamID string, target uuid.UUID, role account.Role) error
	RemoveMember(ctx context.Context, actor uuid.UUID, teamID string, target uuid.UUID) error

	// API tokens are the credential everything outside a browser carries. The
	// raw value comes back from IssueAPIToken once and is never readable again;
	// ListAPITokens returns rows with no field it could appear in.
	IssueAPIToken(
		ctx context.Context, userID uuid.UUID, teamID, name string, ttl time.Duration,
	) (raw string, token account.APIToken, err error)
	ListAPITokens(ctx context.Context, userID uuid.UUID, teamID string) ([]account.APIToken, error)
	RevokeAPIToken(ctx context.Context, userID uuid.UUID, teamID string, id uuid.UUID) error
}

// The engine's own implementation, asserted here so that a signature drifting
// apart from this interface fails the build in the package that defines it.
var _ Accounts = (*account.Service)(nil)

// Options configures the dashboard server.
//
// All three seams arrive here as dependencies. Nothing in this package
// constructs an orchestrator, resolves an identity, or decides what the chrome
// looks like — which is what makes the whole surface reusable by an
// application the engine has never heard of.
type Options struct {
	Orchestrator orchestrator.Orchestrator
	Identity     identity.Provider
	Apps         Apps

	// Slots is optional; DefaultSlots is used when nil.
	Slots SlotProvider

	// Authenticated reports whether a credential is required, purely so the
	// settings page can warn when it is not.
	Authenticated bool
	Version       string

	// AppDomain and CertResolver describe the platform's hostname policy. The
	// dashboard reads them to explain the install on the settings page; the
	// per-app scheme comes from app.App.TLS, which the app service populates.
	//
	// CertResolver is the ACME resolver name, empty when TLS is off.
	AppDomain    string
	CertResolver string

	// Joiner, when set, puts the add-node surface on the router. Left nil the
	// engine offers no way to add a node, which is right for an install with
	// no secret key: it could store nothing and hand out nothing.
	Joiner Joiner

	// Stacks, when set, puts the templates surface on the router.
	Stacks Stacks

	// Nets, when set, puts the per-app Networking surface on the router.
	Nets Nets

	// Logs, when set, puts the log surface on the router.
	Logs Logger

	// Backups, when set, puts the backup surface on the router.
	//
	// Nil leaves it off, which is right for two installs: one whose
	// orchestrator cannot run Jobs, and one with no secret key — the storage
	// credential has to be sealed, and a form that accepted it without a key
	// would store the key to every backup readable in the database those
	// backups are of.
	Backups Backups

	// Pushes, when set, puts the deploy-on-push surface on the router.
	//
	// Nil leaves it off, which is right for an install with no secret key: the
	// webhook secret and the deploy key are both credentials, and one this
	// install cannot seal is one it declines to hold.
	Pushes Pushes

	// Registries, when set, puts the image registry surface on the router.
	// Nil leaves it off: an install with nowhere to push cannot build, and a
	// form for a setting nothing reads is a worse answer than no form.
	Registries Registries

	// Accounts, when set, puts the sign-in surface on the router. Left nil the
	// engine serves no sign-in page at all, which is right for an install
	// resolved by a shared token: a form that could never issue a session is a
	// worse answer than no form.
	Accounts Accounts

	// DatabasePing reports whether the database answers, for the health check.
	// Nil leaves the database out of it, which is what a test server with no
	// database wants.
	DatabasePing func(context.Context) error

	// Alerts tells a team that a deploy or a backup failed. Nil leaves its page
	// off, which is right without a secret key: the addresses are credentials.
	Alerts Alerts

	// Mailer delivers sign-in links. Defaults to the logging transport, which
	// is the break-glass path when mail breaks after accounts are switched on.
	Mailer notify.Mailer

	// BaseURL is the public URL links are built from. Required with Accounts,
	// and deliberately not derived from the request: a link built from the Host
	// BaseURL is the public address the dashboard is reached at.
	//
	// Optional since sign-in became a password. It used to be required because a
	// link had to be built from a configured address rather than from a Host
	// header, which an attacker can point at their own server.
	BaseURL string

	// SessionTTL is how long a signed-in browser stays signed in. Defaults to
	// defaultSessionTTL.
	SessionTTL time.Duration

	// MailTransport names the delivery route — "smtp", "resend" or "log" — so
	// the settings page can show whether links are actually being sent.
	MailTransport string

	// BootstrapTeamID and BootstrapTeamName are the install's configured owner
	// — OZYMANDIS_OWNER_ID and OZYMANDIS_OWNER_NAME. The first person to sign in
	// inherits that team, so the apps an install already deployed under it stay
	// reachable once accounts are switched on. Required with Accounts.
	BootstrapTeamID   string
	BootstrapTeamName string

	Logger *slog.Logger
}

// defaultSessionTTL matches config's default, so a server built without one
// does not quietly outlive what the operator configured.
const defaultSessionTTL = 720 * time.Hour

// Server serves the dashboard.
type Server struct {
	orch      orchestrator.Orchestrator
	ident     identity.Provider
	apps      Apps
	slots     SlotProvider
	authn     bool
	ver       string
	appDomain string
	resolver  string
	log       *slog.Logger

	// joiner answers how a machine joins this cluster. Nil leaves the add-node
	// surface off the router entirely, the way Accounts leaves out sign-in: a
	// page that could never produce a working command is a worse answer than
	// no page.
	joiner Joiner

	// stacks deploys templates. Nil leaves the templates surface off, which is
	// right for an install with no secret key: every stack here mints
	// credentials, and one that could not seal them would fail halfway.
	stacks Stacks

	// nets is an app's routing. Nil leaves the Networking surface off.
	nets Nets

	// registries is where built images go. Nil leaves the Registry surface
	// off, which is right for an install that cannot build anything.
	registries Registries
	pushes     Pushes

	// logs reads container output. Nil leaves the log surface off, which is
	// right for an install whose orchestrator has no containers to read.
	logs Logger

	// backups schedules and restores. Nil leaves the backup surface off.
	backups Backups

	// alerts is where failures are reported to. Nil leaves the page off.
	alerts Alerts

	accounts      Accounts
	dbPing        func(context.Context) error
	mailer        notify.Mailer
	baseURL       string
	sessionTTL    time.Duration
	bootstrapID   string
	bootstrapName string

	// mailTransport names how links are delivered, purely so the settings page
	// can say. "log" means nothing is actually sent.
	mailTransport string
	signInLimit   *attemptLimiter
}

// New validates options and returns a server.
func New(opts Options) (*Server, error) {
	if opts.Orchestrator == nil {
		return nil, errors.New("web: an Orchestrator is required")
	}
	if opts.Identity == nil {
		return nil, errors.New("web: an identity Provider is required")
	}
	if opts.Slots == nil {
		opts.Slots = DefaultSlots{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.Accounts != nil {
		// BaseURL is not required any more. It existed because sign-in was a
		// link that had to be built from a configured address rather than from a
		// Host header an attacker chooses. A password is typed into a form on
		// the page it was served from, so there is no link to build and nothing
		// for a header to redirect.
		//
		// Refused rather than defaulted: without it the first person to sign in
		// lands in a fresh empty team, and the apps the install already deployed
		// belong to an owner nobody can authenticate as. That failure is silent
		// and arrives on the day accounts are switched on.
		if opts.BootstrapTeamID == "" {
			return nil, errors.New(
				"web: a BootstrapTeamID is required with Accounts — without the " +
					"configured owner id the first person to sign in cannot inherit " +
					"the team the install has been running as")
		}
		if opts.Mailer == nil {
			opts.Mailer = notify.NewLog(opts.Logger)
		}
		if opts.SessionTTL <= 0 {
			opts.SessionTTL = defaultSessionTTL
		}
	}
	return &Server{
		orch:      opts.Orchestrator,
		ident:     opts.Identity,
		apps:      opts.Apps,
		slots:     opts.Slots,
		authn:     opts.Authenticated,
		ver:       opts.Version,
		appDomain: opts.AppDomain,
		resolver:  opts.CertResolver,
		log:       opts.Logger,

		joiner:        opts.Joiner,
		stacks:        opts.Stacks,
		nets:          opts.Nets,
		registries:    opts.Registries,
		pushes:        opts.Pushes,
		logs:          opts.Logs,
		backups:       opts.Backups,
		alerts:        opts.Alerts,
		accounts:      opts.Accounts,
		dbPing:        opts.DatabasePing,
		mailer:        opts.Mailer,
		baseURL:       strings.TrimRight(opts.BaseURL, "/"),
		sessionTTL:    opts.SessionTTL,
		bootstrapID:   opts.BootstrapTeamID,
		bootstrapName: opts.BootstrapTeamName,
		mailTransport: cmp.Or(opts.MailTransport, "log"),
		signInLimit:   newAttemptLimiter(signInWindow),
	}, nil
}

// Handler returns the HTTP routes.
//
// Authenticated routes live in a group behind identity.Middleware rather than
// each checking for themselves. A per-handler check is one a handler can
// forget, and the forgotten one is the security bug.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(chimw.RequestID, chimw.Recoverer)

	// A trailing slash is the same page. /apps used to answer it because it was
	// a mounted subtree; the groups below are flat, so it is stated here instead
	// of leaving a typed URL to 404. Paths are normalised before routing, so no
	// pattern — and no gate on one — can be stepped around with a slash.
	r.Use(chimw.StripSlashes)

	// Health is deliberately outside the authenticated group: a load balancer
	// has no credentials, and a health check that needs them is not one.
	r.Get("/healthz", s.health)

	// Static assets are embedded and carry no owner data, so they sit outside
	// the authenticated group too — otherwise the stylesheet 401s on the login
	// page and every error screen renders unstyled.
	//
	// Registered for the two methods that read, rather than for every method: a
	// file server answering POST is a mutating verb on a route that has no role
	// gate and can never need one, which is a thing the next reader has to work
	// out is harmless.
	assets := assetHandler()
	r.Get("/assets/*", assets.ServeHTTP)
	r.Head("/assets/*", assets.ServeHTTP)

	// Sign-in is outside the authenticated group by necessity: someone with no
	// session is exactly who needs it. The POST is a mutating route with no role
	// gate for the same reason — there is no session to read a role from yet.
	if s.accounts != nil {
		r.Get("/sign-in", s.signInPage)
		r.Post("/sign-in", s.signInRequest)

		// Sign-out is POST only. A GET that ends a session is one a prefetching
		// browser, a crawler or an <img> tag on another site can fire, and being
		// signed out by a page you visited is a denial of service with no error
		// message. SameSite=Lax keeps the cookie off cross-site POSTs, which is
		// what makes the POST safe without a token.
		//
		// Both sit outside the authenticated group deliberately: a browser whose
		// session has already been revoked still has to be able to clear its
		// cookie, and a 401 would deny it exactly that.
		r.Post("/sign-out", s.signOut)
		r.Post("/sign-out-everywhere", s.signOutEverywhere)
	}

	r.Group(func(r chi.Router) {
		// With accounts on, an unresolved request is sent to the sign-in page
		// rather than answered 401. A bare 401 is a dead end in a browser:
		// nothing on it to click, and no way to discover where sign-in lives.
		//
		// Only with accounts on. A token-authenticated install has no page to
		// send anyone to, and redirecting an API caller to HTML would turn a
		// clear 401 into a confusing 200.
		if s.accounts != nil {
			r.Use(s.signInRedirect)
		}
		r.Use(identity.Middleware(s.ident))

		// The teams a person may act as, for whatever renders the chrome. Mounted
		// as middleware rather than fetched by each handler, because the switcher
		// belongs to the layout and not to any one page.
		if s.accounts != nil {
			r.Use(s.withTeams)
			// Beside withTeams and for the same reason: the chrome needs to name
			// the person, and this is the group where a session exists to name
			// them from.
			r.Use(s.withViewer)
		}

		// Which optional pages exist, for the same reason and in the same
		// place: the sidebar is built from a path and a context, so without
		// this it offers entries whose routes were never mounted.
		r.Use(s.withSurfaces)

		// The split between these groups is at the line where an action stops
		// being undoable by redeploying. Each gate is on the group rather than in
		// the handlers, so a route added to one of them later is protected
		// whether or not its author thought about roles at all.
		//
		// The paths are written out flat rather than nested under r.Route: a
		// mounted subtree can only belong to one group, and /apps has routes in
		// two.

		// Member: reading everything, and every change a redeploy can undo.
		r.Group(func(r chi.Router) {
			r.Use(s.requireRole(account.RoleMember))

			r.Get("/", s.overview)

			r.Get("/canvas", s.canvasRedirect)
			r.Get("/projects", s.projectList)
			r.Post("/projects", s.projectCreate)
			r.Get("/projects/{slug}", s.projectCanvas)

			// Arranging the canvas sits with the member actions, alongside
			// deploying: moving a card changes a picture, not a workload, and
			// the arrangement can be thrown away and recomputed at any time.
			r.Post("/projects/{slug}/arrange", s.canvasArrange)
			r.Post("/apps/{name}/position", s.canvasPosition)
			r.Get("/apps", s.appList)
			r.Get("/apps/{name}", s.appDetail)
			r.Get("/apps/{name}/variables", s.appDetail)
			r.Get("/apps/{name}/metrics", s.appDetail)
			r.Get("/apps/{name}/storage", s.appDetail)
			r.Get("/apps/{name}/settings", s.appDetail)
			if s.logs != nil {
				r.Get("/apps/{name}/logs", s.appLogs)
				// The fragment stays alongside the stream. It is what the page
				// falls back to where SSE does not survive the network in
				// between, which is a thing that happens and shows as a log
				// pane that never fills.
				r.Get("/apps/{name}/logs/lines", s.appLogsFragment)
				r.Get("/apps/{name}/logs/stream", s.appLogsStream)
				r.Get("/apps/{name}/deployments/{id}/logs", s.deployLogs)
			}
			if s.backups != nil {
				r.Get("/apps/{name}/backups", s.appBackups)
			}

			r.Post("/apps/{name}/scale", s.appScale)
			r.Post("/apps/{name}/redeploy", s.appRedeploy)
			r.Post("/apps/{name}/deployments/{id}/rollback", s.appRollback)

			r.Get("/deployments", s.activity)

			// Readable by any member: knowing who else is in your team is not a
			// privilege. The page offers only the controls the viewer's role can
			// actually use, and every one of those is gated on its own route.
			if s.accounts != nil {
				r.Get("/team", s.teamPage)

				// Member, so anybody can change their own password — the thing
				// to do when you think it is known, and not something that
				// should wait for an admin. Changing someone else's is refused
				// by SetPassword unless the actor is a superuser.
				r.Post("/team/users/{id}/password", s.teamSetPassword)

				// Access tokens sit at member, not owner, and act on the viewer's
				// own credentials only. A token can never carry more authority
				// than the role its holder already has — it is resolved through
				// the same membership join a session is — so gating this at admin
				// would stop a member using the CLI to do things the dashboard
				// already lets them do, which is a restriction on the tool rather
				// than on the permission.
				r.Get("/settings/tokens", s.tokensPage)
				r.Post("/settings/tokens", s.tokenCreate)
				r.Post("/settings/tokens/{id}/revoke", s.tokenRevoke)
			}

			r.Get("/cluster", s.clusterNodes)
			r.Get("/cluster/nodes", s.clusterNodes)
			r.Get("/cluster/pods", s.clusterPods)
			r.Get("/cluster/volumes", s.clusterVolumes)
			r.Get("/cluster/events", s.clusterEvents)
			r.Get("/settings", s.settings)

			// Switching team is gated at member because that is what holding any
			// session amounts to — the gate proves this browser is acting in a team
			// it belongs to. Which team it may move to is a separate question, and
			// one only the account service can answer, so it answers it.
			//
			// POST because it changes what every later request is scoped by. A GET
			// would let a prefetch or a crawler move somebody into another team.
			if s.accounts != nil {
				r.Post("/teams/switch", s.teamSwitch)
			}
		})

		// Admin: everything a redeploy cannot undo, and who is in the team.
		r.Group(func(r chi.Router) {
			r.Use(s.requireRole(account.RoleAdmin))

			r.Post("/apps/{name}/delete", s.appDelete)

			// Creating an app is admin, matching the API. A new app is created
			// with its variables, and setting a variable is admin everywhere
			// else because the value is usually a credential — so creation at
			// member was a way to set one around that gate. A stack is several
			// apps, so it follows.
			r.Get("/apps/new", s.appNew)
			r.Post("/apps", s.appCreate)
			if s.stacks != nil {
				r.Get("/templates", s.templateList)
				r.Post("/templates", s.templateDeploy)
			}

			// Storage sits with the admin actions rather than the member ones:
			// attaching changes how the app deploys, and deleting destroys what
			// it holds. Neither is undoable by redeploying, which is the line.
			// Variables sit with the admin actions: a value here is often the
			// credential the app runs as, and setting one is not undone by a
			// redeploy.
			r.Post("/apps/{name}/project", s.appMove)
			r.Post("/apps/{name}/health", s.healthSet)
			r.Post("/apps/{name}/command", s.commandSet)
			r.Post("/apps/{name}/resources", s.resourcesSet)
			r.Post("/apps/{name}/release-command", s.releaseCommandSet)

			// Deploy on push. Gated on Pushes being wired, which needs a secret
			// key: the webhook secret and the deploy key are both credentials,
			// and an install that cannot seal them declines to hold them rather
			// than storing them readable.
			if s.pushes != nil {
				r.Post("/apps/{name}/auto-deploy", s.autoDeploySet)
				r.Post("/apps/{name}/deploy-key", s.deployKeyGenerate)
			}
			r.Post("/apps/{name}/variables", s.variableSet)
			r.Post("/apps/{name}/variables/import", s.variableImport)
			r.Post("/apps/{name}/variables/{key}/delete", s.variableDelete)

			if s.nets != nil {
				r.Post("/apps/{name}/networking", s.networkingSet)
				r.Post("/apps/{name}/domains", s.domainAdd)
				r.Post("/apps/{name}/domains/{id}/verify", s.domainVerify)
				r.Post("/apps/{name}/domains/{id}/delete", s.domainRemove)
			}

			// Backups. Grouped with the other writes rather than gated at
			// owner: what these change is one app's own data, which is the
			// same thing every other route in this group changes. The
			// install-wide destination is a different question and is gated
			// separately, below.
			if s.backups != nil {
				r.Post("/apps/{name}/backups/policy", s.backupPolicySet)
				r.Post("/apps/{name}/backups/disable", s.backupDisable)
				r.Post("/apps/{name}/backups/run", s.backupNow)
				r.Post("/apps/{name}/backups/snapshots", s.backupSnapshots)
				r.Post("/apps/{name}/backups/restore", s.backupRestore)
			}

			// One team's own destinations, so its admins manage them.
			if s.alerts != nil {
				r.Get("/settings/alerts", s.alertsPage)
				r.Post("/settings/alerts", s.alertAdd)
				r.Post("/settings/alerts/{id}/test", s.alertTest)
				r.Post("/settings/alerts/{id}/delete", s.alertDelete)
			}

			r.Post("/apps/{name}/storage", s.storageAttach)
			r.Post("/apps/{name}/storage/{volume}/resize", s.storageResize)
			r.Post("/apps/{name}/storage/{volume}/delete", s.storageDelete)

			if s.accounts != nil {
				r.Post("/team/users", s.teamCreateUser)
				r.Post("/team/users/{id}/delete", s.teamDeleteUser)
				r.Post("/team/members/{id}/remove", s.teamRemoveMember)
			}
		})

		// The cluster's own settings, gated at owner whether or not accounts
		// are switched on.
		//
		// Not in the group below, because that one only exists when there are
		// accounts. A single-owner install has one principal who is already the
		// owner, and leaving these routes off it would mean the only kind of
		// install that certainly has a cluster is the one that cannot add a
		// node to it.
		//
		// The superuser rather than any team role, because a node is
		// cluster-scoped while every role here is team-scoped: a node one team adds runs every other
		// team's workloads and can read the secrets mounted into them. That is
		// the same class of decision as appointing an admin, which is the line
		// owner already draws.
		if s.joiner != nil {
			r.Group(func(r chi.Router) {
				r.Use(s.requireSuperuser)

				r.Get("/cluster/dns", s.dnsSettings)
				r.Post("/cluster/dns", s.dnsSet)

				r.Get("/cluster/nodes/add", s.nodeAdd)
				r.Get("/cluster/nodes/add/status", s.nodeAddFragment)
				r.Post("/cluster/join", s.nodeJoinSet)
			})
		}

		// The backup destination, gated at owner for the same reason the
		// registry is: one destination serves every team, and the credential
		// stored here opens the place every team's backups are kept. Reading
		// it is as consequential as writing it — the bucket and endpoint tell
		// somebody where to go looking — so the GET is inside the gate too.
		if s.backups != nil {
			r.Group(func(r chi.Router) {
				r.Use(s.requireRole(account.RoleOwner))

				r.Get("/settings/backups", s.backupDestination)
				r.Post("/settings/backups", s.backupDestinationSet)
				r.Post("/settings/backups/clear", s.backupDestinationClear)
			})
		}

		// The registry, gated the same way and for the same reason. One
		// registry serves every team, and the credential stored here can push
		// images the cluster will then run — so setting it is not a decision
		// one team's admin makes on behalf of the others.
		//
		// Its own group rather than the joiner's: an install can have a
		// registry and no way to add nodes, or the reverse, and coupling them
		// would switch off a working feature because an unrelated one is
		// unavailable.
		if s.registries != nil {
			r.Group(func(r chi.Router) {
				r.Use(s.requireSuperuser)

				// Reached from an app's HTTP logs tab, gated here rather than
				// there: it restarts the ingress controller for the whole
				// cluster, which is the same class of decision as adding a node.
				r.Post("/apps/{name}/logs/http/enable", s.httpLogsEnable)

				r.Get("/cluster/registry", s.registrySettings)
				r.Post("/cluster/registry", s.registrySet)
				r.Post("/cluster/registry/clear", s.registryClear)
			})
		}

		// Taking a machine out of service is the other half of putting one in,
		// and the same reasoning gates it: a node is cluster-scoped, so it is
		// not a decision one team's admin makes for every other team.
		//
		// Its own group rather than the one above, because the two abilities are
		// unrelated. Joining needs a key to seal a token; draining needs a
		// credential that can evict across namespaces. An install can have
		// either without the other, and coupling them would switch off a working
		// feature because an unrelated one was unavailable.
		if _, ok := s.nodeManager(); ok {
			r.Group(func(r chi.Router) {
				r.Use(s.requireSuperuser)

				r.Get("/cluster/nodes/{name}", s.nodeDetail)
				r.Get("/cluster/nodes/{name}/status", s.nodeDetailFragment)
				r.Post("/cluster/nodes/{name}/cordon", s.nodeCordon)
				r.Post("/cluster/nodes/{name}/drain", s.nodeDrain)
				r.Post("/cluster/nodes/{name}/remove", s.nodeRemove)
			})
		}

		// Owner: everything that changes who can administer.
		//
		// Appointing an admin is ownership. An admin allowed to appoint another
		// admin could appoint an owner next, which is every permission the team
		// has.
		if s.accounts != nil {
			r.Group(func(r chi.Router) {
				r.Use(s.requireRole(account.RoleOwner))

				r.Post("/team/members/{id}/role", s.teamSetRole)

				// Deleting a team is deliberately absent rather than stubbed. It
				// cascades to every app row the team owns while leaving the
				// workloads running in the cluster, and nothing here reconciles
				// that. A route answering 501 is worse than no route: advertised,
				// gated, and useless.
			})
		}
	})

	return r
}

// detailTab derives which tab is selected from the trailing path segment,
// rather than a query parameter, so each tab is a real bookmarkable URL.
func detailTab(r *http.Request) string {
	switch {
	case strings.HasSuffix(r.URL.Path, "/variables"):
		return "variables"
	case strings.HasSuffix(r.URL.Path, "/metrics"):
		return "metrics"
	case strings.HasSuffix(r.URL.Path, "/storage"):
		return "storage"
	case strings.HasSuffix(r.URL.Path, "/settings"):
		return "settings"
	}
	return ""
}

// health answers 200 only when both things the control plane cannot work
// without are answering: the cluster and the database.
//
// Everything that decides whether an install is fit to keep — the installer,
// the upgrader's rollback, the release pipeline — reads this status code, so a
// dependency missing from it is a failure those cannot see. The database was
// one: a binary on a schema it could not query still answered ok.
//
// The body names which side is down and nothing more. This is outside the
// sign-in, and a raw client error carries addresses and certificate details
// that are nobody's business from there; the overview page has the detail.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
	defer cancel()

	body := map[string]any{"status": "ok", "version": s.ver}
	code := http.StatusOK

	if err := s.orch.Ping(ctx); err != nil {
		s.log.Warn("health: cluster", slog.String("error", err.Error()))
		body["status"] = "degraded"
		body["cluster"] = "unreachable"
		code = http.StatusServiceUnavailable
	}
	if s.dbPing != nil {
		if err := s.dbPing(ctx); err != nil {
			s.log.Warn("health: database", slog.String("error", err.Error()))
			body["status"] = "degraded"
			body["database"] = "unreachable"
			code = http.StatusServiceUnavailable
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// healthTimeout bounds the whole check, so a dependency that hangs is reported
// as down rather than leaving the probe hanging with it.
const healthTimeout = 5 * time.Second

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)

	data := OverviewData{OwnerName: displayName(owner), ClusterOK: true}
	if err := s.orch.Ping(ctx); err != nil {
		data.ClusterOK = false
		data.ClusterError = err.Error()
	}
	if summary, err := s.orch.ClusterSummary(ctx); err == nil {
		data.Summary = summary
	}
	if s.apps != nil {
		if apps, err := s.apps.List(ctx, owner.ID); err == nil {
			data.Apps = apps
			data.AppCount = int64(len(apps))
		} else {
			s.log.Error("list apps", slog.String("error", err.Error()))
		}

		// A chart that cannot be drawn is left out rather than shown empty.
		// An empty chart says "you have deployed nothing", and saying that
		// because a query failed is worse than saying nothing at all.
		if activity, err := s.apps.DeployActivity(ctx, owner.ID, deployWindowDays); err == nil {
			data.Activity = activity
		} else {
			s.log.Error("deploy activity", slog.String("error", err.Error()))
		}
	}

	s.render(w, r, Overview(data))
}

func (s *Server) appList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)

	var apps []app.App
	if s.apps != nil {
		var err error
		if apps, err = s.apps.List(ctx, owner.ID); err != nil {
			s.log.Error("list apps", slog.String("error", err.Error()))
		}
	}
	s.render(w, r, AppList(apps))
}

func (s *Server) appNew(w http.ResponseWriter, r *http.Request) {
	data := NewAppData{Sources: s.sources(r.Context())}

	src := app.Source(r.URL.Query().Get("source"))
	if src == "" {
		// No source chosen: show the picker rather than defaulting to one.
		// Defaulting is how a database gets deployed as a bare image.
		s.render(w, r, NewApp(data))
		return
	}

	blueprint, err := app.BlueprintForWith(src, s.capabilities(r.Context()))
	if err != nil {
		// Back to the picker, where the source is listed with the reason it
		// cannot be used. Rendering the form anyway would offer a create that
		// is refused at the end for a reason the form never mentioned.
		s.render(w, r, NewApp(data))
		return
	}

	data.Source = src
	data.Blueprint = blueprint
	data.Form = NewAppForm{Replicas: "1", Port: strconv.Itoa(int(blueprint.Port))}
	if blueprint.Image != "" {
		data.Form.Image = blueprint.Image
	}
	s.render(w, r, NewApp(data))
}

func (s *Server) appCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)

	if s.apps == nil {
		s.renderErr(w, r, NewAppForm{}, "no database is configured")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderErr(w, r, NewAppForm{}, "could not read the form")
		return
	}

	source := app.Source(r.FormValue("source"))
	if source == "" {
		source = app.SourceImage
	}

	form := NewAppForm{
		Name:       strings.TrimSpace(r.FormValue("name")),
		Image:      strings.TrimSpace(r.FormValue("image")),
		Port:       r.FormValue("port"),
		Replicas:   r.FormValue("replicas"),
		Env:        r.FormValue("env"),
		Command:    strings.TrimSpace(r.FormValue("command")),
		RepoURL:    strings.TrimSpace(r.FormValue("repo_url")),
		RepoBranch: strings.TrimSpace(r.FormValue("repo_branch")),
		RepoSubdir: strings.TrimSpace(r.FormValue("repo_subdir")),
	}

	port, err := parseIntField(form.Port, 0)
	if err != nil {
		s.renderErr(w, r, form, "port must be a number")
		return
	}
	replicas, err := parseIntField(form.Replicas, 1)
	if err != nil {
		s.renderErr(w, r, form, "replicas must be a number")
		return
	}
	env, err := parseEnv(form.Env)
	if err != nil {
		s.renderErrFor(w, r, source, form, err.Error())
		return
	}

	_, err = s.apps.Create(ctx, owner.ID, app.CreateInput{
		Source:   source,
		Name:     form.Name,
		Image:    form.Image,
		Port:     int32(port),
		Replicas: int32(replicas),
		Env:      env,
		Command:  form.Command,
		Repo: app.Repo{
			URL: form.RepoURL, Branch: form.RepoBranch, Subdir: form.RepoSubdir,
		},
	})
	if err != nil {
		s.log.Warn("create app failed",
			slog.String("name", form.Name), slog.String("error", err.Error()))
		s.renderErrFor(w, r, source, form, err.Error())
		return
	}

	http.Redirect(w, r, "/apps/"+form.Name, http.StatusSeeOther)
}

// renderErrFor keeps the chosen source on a failed submission, so a typo in
// the name does not send somebody back to the picker to choose again.
func (s *Server) renderErrFor(
	w http.ResponseWriter, r *http.Request, src app.Source, form NewAppForm, msg string,
) {
	data := NewAppData{Error: msg, Form: form, Sources: s.sources(r.Context())}
	if b, err := app.BlueprintForWith(src, s.capabilities(r.Context())); err == nil {
		data.Source, data.Blueprint = src, b
	}
	w.WriteHeader(http.StatusUnprocessableEntity)
	s.render(w, r, NewApp(data))
}

func (s *Server) renderErr(w http.ResponseWriter, r *http.Request, form NewAppForm, msg string) {
	w.WriteHeader(http.StatusUnprocessableEntity)
	s.render(w, r, NewApp(NewAppData{Error: msg, Form: form}))
}

func (s *Server) appScale(w http.ResponseWriter, r *http.Request) {
	owner := identity.MustFromContext(r.Context())
	name := chi.URLParam(r, "name")

	replicas, err := parseIntField(r.FormValue("replicas"), 1)
	if err != nil || s.apps == nil {
		http.Redirect(w, r, "/apps/"+name, http.StatusSeeOther)
		return
	}
	if _, err := s.apps.Scale(r.Context(), owner.ID, name, int32(replicas)); err != nil {
		s.log.Error("scale", slog.String("app", name), slog.String("error", err.Error()))
		s.appActionFailed(w, r, name, "settings", err)
		return
	}
	http.Redirect(w, r, "/apps/"+name, http.StatusSeeOther)
}

// appMove draws an app on a different project's canvas.
func (s *Server) appMove(w http.ResponseWriter, r *http.Request) {
	owner := identity.MustFromContext(r.Context())
	name := chi.URLParam(r, "name")

	slug := r.FormValue("project")
	if s.apps == nil || slug == "" {
		http.Redirect(w, r, "/apps/"+name+"/settings", http.StatusSeeOther)
		return
	}

	if err := s.apps.MoveApp(r.Context(), owner.ID, name, slug); err != nil {
		s.log.Error("move app",
			slog.String("app", name), slog.String("project", slug),
			slog.String("error", err.Error()))
		s.appActionFailed(w, r, name, "settings", err)
		return
	}

	// Back to the app, which is now on another canvas — the redirect resolves
	// the project from the app, so this lands on the one it moved to rather
	// than on the one it left.
	http.Redirect(w, r, "/apps/"+name+"/settings", http.StatusSeeOther)
}

func (s *Server) appRedeploy(w http.ResponseWriter, r *http.Request) {
	owner := identity.MustFromContext(r.Context())
	name := chi.URLParam(r, "name")

	if s.apps != nil {
		if err := s.apps.Redeploy(r.Context(), owner.ID, name); err != nil {
			// Surfaced, not merely logged. A redirect after a failure shows the
			// page somebody expected, with the workload unchanged and nothing
			// on screen to say so — which is how a broken deploy goes unnoticed.
			s.log.Error("redeploy", slog.String("app", name), slog.String("error", err.Error()))
			s.appActionFailed(w, r, name, "", err)
			return
		}
	}
	http.Redirect(w, r, "/apps/"+name, http.StatusSeeOther)
}

func (s *Server) appRollback(w http.ResponseWriter, r *http.Request) {
	owner := identity.MustFromContext(r.Context())
	name := chi.URLParam(r, "name")

	target, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if s.apps != nil {
		if _, err := s.apps.Rollback(r.Context(), owner.ID, name, target); err != nil {
			s.log.Error("roll back", slog.String("app", name), slog.String("error", err.Error()))
			s.appActionFailed(w, r, name, "", err)
			return
		}
	}
	http.Redirect(w, r, "/apps/"+name, http.StatusSeeOther)
}

func (s *Server) appDelete(w http.ResponseWriter, r *http.Request) {
	owner := identity.MustFromContext(r.Context())
	name := chi.URLParam(r, "name")

	if s.apps != nil {
		if err := s.apps.Delete(r.Context(), owner.ID, name); err != nil {
			s.log.Error("delete", slog.String("app", name), slog.String("error", err.Error()))
			s.appActionFailed(w, r, name, "settings", err)
			return
		}
	}
	http.Redirect(w, r, "/apps", http.StatusSeeOther)
}

func (s *Server) activity(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)

	var data ActivityData
	if s.apps != nil {
		items, err := s.apps.RecentActivity(ctx, owner.ID, 50)
		if err != nil {
			s.log.Error("recent activity", slog.String("error", err.Error()))
		}
		data.Items = items
	}
	s.render(w, r, Activity(data))
}

func (s *Server) clusterVolumes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	data := VolumesData{OK: true}

	// The owner comes from the resolved identity, never from the request. A
	// cluster page that listed every namespace was correct while the engine had
	// one owner and is a disclosure now that it has teams.
	owner := identity.MustFromContext(ctx)

	volumes, err := s.orch.Volumes(ctx, orchestrator.OwnerID(owner.ID))
	if err != nil {
		data.OK = false
		data.Error = err.Error()
	}
	data.Volumes = volumes

	s.render(w, r, Volumes(data))
}

func (s *Server) clusterEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	data := EventsData{OK: true}

	// Deeper than a page, so searching has something to search. The window is
	// still bounded: Kubernetes discards events after an hour or so anyway, and
	// reading without a limit would make a busy cluster's churn this page's
	// problem.
	// The viewer's own team's events. The whole cluster's only for a
	// superuser, or on an install with no accounts, where the one owner is
	// everybody: an event names another team's pods, images and failures.
	owner := orchestrator.OwnerID(identity.MustFromContext(ctx).ID)
	if viewer, ok := s.viewerFor(r); s.accounts == nil || (ok && viewer.IsSuperuser) {
		owner = ""
	}
	events, err := s.orch.Events(ctx, owner, eventReadLimit)
	if err != nil {
		data.OK = false
		data.Error = err.Error()
	}

	query, number := pageRequest(r)
	data.Events, data.Page = paginate(events, query, number,
		"/cluster/events", nil, eventMatches)
	data.Read = len(events)

	s.render(w, r, Events(data))
}

// eventReadLimit is how much of the cluster's event stream is read.
//
// Larger than a page and far smaller than everything. Searching only sees what
// was read, which the page says rather than implying it searched history.
const eventReadLimit = 1000

// eventMatches is what a search looks at.
//
// Every field shown on the row, so what somebody can see is what they can
// search for. A search that silently ignored the message column would be worse
// than none: it would answer "no matches" about text on the screen.
func eventMatches(e orchestrator.EventInfo, needle string) bool {
	return strings.Contains(strings.ToLower(e.Object), needle) ||
		strings.Contains(strings.ToLower(e.Reason), needle) ||
		strings.Contains(strings.ToLower(e.Message), needle) ||
		strings.Contains(strings.ToLower(e.Namespace), needle) ||
		strings.Contains(strings.ToLower(e.Type), needle)
}

func (s *Server) clusterNodes(w http.ResponseWriter, r *http.Request) {
	s.renderCluster(w, r, "nodes")
}

func (s *Server) clusterPods(w http.ResponseWriter, r *http.Request) {
	s.renderCluster(w, r, "pods")
}

func (s *Server) renderCluster(w http.ResponseWriter, r *http.Request, tab string) {
	ctx := r.Context()
	data := ClusterData{Tab: tab, OK: true}

	// Shown only to somebody the page behind it would actually admit. A control
	// that leads to a 403 tells the viewer they have a permission they do not.
	if role, ok := s.roleOf(r); ok && role.AtLeast(account.RoleOwner) {
		data.CanAddNode = s.joiner != nil
		_, data.CanManageNodes = s.nodeManager()
	}

	if err := s.orch.Ping(ctx); err != nil {
		data.OK = false
		data.Error = err.Error()
	}
	if summary, err := s.orch.ClusterSummary(ctx); err == nil {
		data.Summary = summary
	} else {
		data.OK = false
		data.Error = err.Error()
	}

	switch tab {
	case "pods":
		if pods, err := s.orch.Pods(ctx, orchestrator.PodListOptions{
			Owner: orchestrator.OwnerID(identity.MustFromContext(ctx).ID),
		}); err == nil {
			data.Pods = pods
		}
	default:
		if nodes, err := s.orch.Nodes(ctx); err == nil {
			data.Nodes = nodes
		}
	}

	s.render(w, r, Cluster(data))
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	owner := identity.MustFromContext(r.Context())
	s.render(w, r, Settings(SettingsData{
		OwnerID:       owner.ID,
		OwnerName:     displayName(owner),
		Authenticated: s.authn,
		Version:       s.ver,
		ClusterOK:     s.orch.Ping(r.Context()) == nil,
		AppDomain:     s.appDomain,
		CertResolver:  s.resolver,
		AccountsOn:    s.accounts != nil,
		MailTransport: s.mailTransport,
		SessionTTL:    s.sessionTTL.String(),
	}))
}

// renderWithCrumb renders a page and appends a final breadcrumb segment.
//
// The SlotProvider cannot know an app's name — only the handler that loaded it
// can — so the trailing crumb is appended here rather than pushing resource
// lookups into the chrome.
func (s *Server) renderWithCrumb(
	w http.ResponseWriter, r *http.Request, page templ.Component, crumb string,
) {
	slots := s.slots.Slots(r.Context(), r)
	if crumb != "" {
		slots.Breadcrumb = append(slots.Breadcrumb, Crumb{Label: crumb})
	}
	s.renderWithSlots(w, r, slots, page)
}

// renderSignedOut renders a page for a visitor who has no session.
//
// The provider's brand survives, so an application wrapping the engine still
// presents its own product on the page where people arrive. Its navigation does
// not: every link in it needs a session, and offering a signed-out visitor a
// column of links that will bounce them straight back here is worse than
// offering none.
func (s *Server) renderSignedOut(
	w http.ResponseWriter, r *http.Request, status int, title string, page templ.Component,
) {
	slots := s.slots.Slots(r.Context(), r)
	slots.Title = title
	slots.Nav = nil
	slots.Breadcrumb = nil
	slots.HeaderTools = nil
	slots.SidebarTop = nil
	slots.SidebarFooter = nil
	slots.Banner = nil

	// Content-Type before the status line: set afterwards it is dropped, and a
	// rejected address would come back as a page the browser renders as text.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := Layout(slots, page).Render(r.Context(), w); err != nil {
		s.log.Error("render failed",
			slog.String("path", r.URL.Path), slog.String("error", err.Error()))
	}
}

// render wraps a page in the layout, filling the chrome from the injected
// SlotProvider.
func (s *Server) render(w http.ResponseWriter, r *http.Request, page templ.Component) {
	s.renderWithSlots(w, r, s.slots.Slots(r.Context(), r), page)
}

func (s *Server) renderWithSlots(
	w http.ResponseWriter, r *http.Request, slots Slots, page templ.Component,
) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := Layout(slots, page).Render(r.Context(), w); err != nil {
		// The response is already partly written by this point, so there is
		// nothing useful to send the client. Log and move on.
		s.log.Error("render failed",
			slog.String("path", r.URL.Path),
			slog.String("error", err.Error()),
		)
	}
}

func displayName(o identity.Owner) string {
	if o.DisplayName != "" {
		return o.DisplayName
	}
	return o.ID
}

func parseIntField(s string, fallback int) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback, nil
	}
	return strconv.Atoi(s)
}

// parseEnv reads KEY=value lines.
//
// Blank lines and # comments are skipped so a user can paste a .env file
// without editing it first.
func parseEnv(raw string) (map[string]string, error) {
	out := map[string]string{}
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !found || key == "" {
			return nil, errors.New("environment must be one KEY=value per line")
		}
		out[key] = strings.TrimSpace(value)
	}
	return out, nil
}

// sources lists what an app can be created from on this install.
//
// Asked of the service rather than of the package, because whether a source
// works depends on how this install is configured — and a picker built from
// the static list offers building on an install with nowhere to push.
func (s *Server) sources(ctx context.Context) []app.Blueprint {
	if c, ok := s.apps.(interface {
		Sources(context.Context) []app.Blueprint
	}); ok {
		return c.Sources(ctx)
	}
	return app.Blueprints()
}

// capabilities is what this install can do, for the same reason.
func (s *Server) capabilities(ctx context.Context) app.Capabilities {
	if c, ok := s.apps.(interface {
		Capabilities(context.Context) app.Capabilities
	}); ok {
		return c.Capabilities(ctx)
	}
	return app.Capabilities{}
}
