package web

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kingzion24/ozymandis/internal/app"
	"github.com/kingzion24/ozymandis/internal/envfile"
	"github.com/kingzion24/ozymandis/internal/identity"
)

// gib is the unit the form works in. Bytes are what the engine stores, because
// comparing sizes is what enforces grow-only and arithmetic on bytes has no
// rounding to argue about; gigabytes are what a person types.
const gib = 1 << 30

// storageAttach adds a volume to an app.
func (s *Server) storageAttach(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	size, err := sizeFromForm(r.FormValue("size_gb"))
	if err != nil {
		s.storageFailed(w, r, name, err)
		return
	}

	if _, err := s.apps.AttachVolume(ctx, owner.ID, name, app.VolumeInput{
		Name:      strings.TrimSpace(r.FormValue("name")),
		MountPath: strings.TrimSpace(r.FormValue("mount_path")),
		SizeBytes: size,
	}); err != nil {
		s.storageFailed(w, r, name, err)
		return
	}

	http.Redirect(w, r, "/apps/"+name+"/storage", http.StatusSeeOther)
}

// storageResize grows a volume. It cannot shrink one.
func (s *Server) storageResize(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	size, err := sizeFromForm(r.FormValue("size_gb"))
	if err != nil {
		s.storageFailed(w, r, name, err)
		return
	}

	if err := s.apps.ResizeVolume(
		ctx, owner.ID, name, chi.URLParam(r, "volume"), size,
	); err != nil {
		s.storageFailed(w, r, name, err)
		return
	}

	http.Redirect(w, r, "/apps/"+name+"/storage", http.StatusSeeOther)
}

// storageDelete removes a volume, once its name has been typed back.
//
// Confirmation is the volume's own name rather than a checkbox, for the same
// reason the app delete form asks: the cost of getting this wrong is data that
// does not come back, and a checkbox is something a person clicks past.
func (s *Server) storageDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")
	volume := chi.URLParam(r, "volume")

	if strings.TrimSpace(r.FormValue("confirm")) != volume {
		s.storageFailed(w, r, name, errors.New(
			"type the volume's name to confirm — deleting it destroys what it holds"))
		return
	}

	// Detached in the same call: the workload is applied without the mount
	// before the row goes, so the pod has let go by the time the claim is
	// unreferenced.
	if err := s.apps.DeleteVolume(ctx, owner.ID, name, volume, true); err != nil {
		s.storageFailed(w, r, name, err)
		return
	}

	http.Redirect(w, r, "/apps/"+name+"/storage", http.StatusSeeOther)
}

// sizeFromForm reads a size in gigabytes.
func sizeFromForm(raw string) (int64, error) {
	gb, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || gb <= 0 {
		return 0, errors.New("size must be a whole number of gigabytes, at least 1")
	}
	if gb > 1024 {
		return 0, errors.New("size must be at most 1024 GB")
	}
	return gb * gib, nil
}

// storageFailed re-renders the tab with the reason.
//
// Rendered rather than redirected, so the message arrives with the form that
// produced it and the person can see what they typed.
func (s *Server) storageFailed(
	w http.ResponseWriter, r *http.Request, appName string, cause error,
) {
	status := http.StatusUnprocessableEntity
	switch {
	case errors.Is(cause, app.ErrNotFound), errors.Is(cause, app.ErrVolumeNotFound):
		status = http.StatusNotFound
	case errors.Is(cause, app.ErrVolumeAttached):
		status = http.StatusConflict
	default:
		s.log.Info("storage change refused",
			slog.String("app", appName), slog.String("reason", cause.Error()))
	}

	a, err := s.apps.Get(r.Context(), identity.MustFromContext(r.Context()).ID, appName)
	if err != nil {
		http.Error(w, cause.Error(), status)
		return
	}

	w.WriteHeader(status)
	d := s.detailBase(a, "storage")
	d.Error = cause.Error()
	s.render(w, r, AppDetail(d))
}

// variableSet stores an environment variable.
func (s *Server) variableSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	err := s.apps.SetVariable(ctx, owner.ID, name, app.VariableInput{
		Key: r.FormValue("key"), Value: r.FormValue("value"),
		Secret: r.FormValue("secret") != "",
	})
	if err != nil {
		s.variableFailed(w, r, name, err)
		return
	}
	http.Redirect(w, r, "/apps/"+name+"/variables", http.StatusSeeOther)
}

// variableDelete removes one.
// variableImport sets every KEY=value line in a pasted block.
//
// The alternative to this is twelve round-trips through the single-key form to
// seed one app, which is enough friction that the credentials end up somewhere
// easier instead. Additive for the same reason the API's PUT is: a paste that
// has drifted from what the app runs must not unset what it has stopped
// mentioning, because that is an outage produced by a stale clipboard.
func (s *Server) variableImport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	vars, err := envfile.Parse(strings.NewReader(r.FormValue("env")))
	if err != nil {
		s.variableFailed(w, r, name, err)
		return
	}
	if len(vars) == 0 {
		s.variableFailed(w, r, name,
			errors.New("there is nothing to set: paste KEY=value lines"))
		return
	}

	sealed := r.FormValue("secret") != ""

	// Sorted so a partial failure is deterministic — the same paste against the
	// same app stops at the same key rather than at whichever one map iteration
	// happened to reach first.
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		err := s.apps.SetVariable(ctx, owner.ID, name, app.VariableInput{
			Key: k, Value: vars[k], Secret: sealed,
		})
		if err != nil {
			// Named, because the keys before it are written and there is no
			// transaction spanning them. Saying which one it stopped at is the
			// difference between resuming and starting again.
			s.variableFailed(w, r, name, fmt.Errorf("setting %s: %w", k, err))
			return
		}
	}

	http.Redirect(w, r, "/apps/"+name+"/variables", http.StatusSeeOther)
}

func (s *Server) variableDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	if err := s.apps.DeleteVariable(ctx, owner.ID, name, chi.URLParam(r, "key")); err != nil {
		s.variableFailed(w, r, name, err)
		return
	}
	http.Redirect(w, r, "/apps/"+name+"/variables", http.StatusSeeOther)
}

// variableFailed re-renders the tab with the reason.
func (s *Server) variableFailed(
	w http.ResponseWriter, r *http.Request, appName string, cause error,
) {
	status := http.StatusUnprocessableEntity
	switch {
	case errors.Is(cause, app.ErrNotFound), errors.Is(cause, app.ErrVariableNotFound):
		status = http.StatusNotFound
	case errors.Is(cause, app.ErrNoSecretKey):
		// The install cannot do what was asked, which is a server-side
		// condition rather than a mistake in what was typed.
		status = http.StatusNotImplemented
	}

	a, err := s.apps.Get(r.Context(), identity.MustFromContext(r.Context()).ID, appName)
	if err != nil {
		http.Error(w, cause.Error(), status)
		return
	}

	w.WriteHeader(status)
	d := s.detailBase(a, "variables")
	d.Error = cause.Error()
	s.render(w, r, AppDetail(d))
}

// healthSet points the app's probe at a path, or removes it.
func (s *Server) healthSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	err := s.apps.SetHealth(ctx, owner.ID, name,
		r.FormValue("health_path"), r.FormValue("liveness") != "")
	if err != nil {
		s.appActionFailed(w, r, name, "settings", err)
		return
	}
	http.Redirect(w, r, "/apps/"+name+"/settings", http.StatusSeeOther)
}

// commandSet replaces the image's entrypoint, or restores it.
func (s *Server) commandSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	if err := s.apps.SetCommand(ctx, owner.ID, name, r.FormValue("command")); err != nil {
		s.appActionFailed(w, r, name, "settings", err)
		return
	}
	http.Redirect(w, r, "/apps/"+name+"/settings", http.StatusSeeOther)
}

// resourcesSet sets an app's cpu/memory request and limit, or clears them.
//
// Full replace, the same convention the form itself uses: every field is
// always in the POST body, blank when its input was left empty, so there is
// no "field omitted" case here to distinguish from "field cleared" the way
// the CLI has to when a flag is simply absent.
func (s *Server) resourcesSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	_, err := s.apps.SetResources(ctx, owner.ID, name,
		r.FormValue("cpu_request"), r.FormValue("cpu_limit"),
		r.FormValue("memory_request"), r.FormValue("memory_limit"))
	if err != nil {
		s.appActionFailed(w, r, name, "settings", err)
		return
	}
	http.Redirect(w, r, "/apps/"+name+"/settings", http.StatusSeeOther)
}

// releaseCommandSet sets what runs against a new image before traffic moves.
func (s *Server) releaseCommandSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	err := s.apps.SetReleaseCommand(ctx, owner.ID, name, r.FormValue("release_command"))
	if err != nil {
		s.appActionFailed(w, r, name, "settings", err)
		return
	}
	http.Redirect(w, r, "/apps/"+name+"/settings", http.StatusSeeOther)
}

// autoDeploySet turns deploy-on-push on or off.
//
// Generating the webhook secret happens here rather than at app creation: a
// secret minted for an app nobody enabled is a credential sitting in the
// database for no reason, and the moment somebody switches this on is the
// moment they are looking at the page that shows it to them.
func (s *Server) autoDeploySet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	on := r.FormValue("auto_deploy") == "on"
	secret, err := s.pushes.SetAutoDeploy(ctx, owner.ID, name, on)
	if err != nil {
		s.appActionFailed(w, r, name, "settings", err)
		return
	}

	if secret != "" {
		// Shown once, on the response that created it — never via a redirect,
		// which would put a live credential in the browser history and in the
		// access log of anything in front of this.
		s.appActionNoticed(w, r, name, "settings",
			"Deploy on push is on. Add this webhook to your repository, with the "+
				"secret below — it is shown once.\n"+
				s.baseURL+"/webhooks/github\nSecret: "+secret)
		return
	}
	http.Redirect(w, r, "/apps/"+name+"/settings", http.StatusSeeOther)
}

// deployKeyGenerate mints a key pair for cloning a private repository.
func (s *Server) deployKeyGenerate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	owner := identity.MustFromContext(ctx)
	name := chi.URLParam(r, "name")

	key, err := s.pushes.GenerateDeployKey(ctx, owner.ID, name)
	if err != nil {
		s.appActionFailed(w, r, name, "settings", err)
		return
	}

	s.appActionNoticed(w, r, name, "settings",
		"Add this as a deploy key on your repository. Read access is enough — "+
			"Ozymandis only clones.\n"+key.Public)
}

// appActionFailed re-renders a tab with the reason it refused.
func (s *Server) appActionFailed(
	w http.ResponseWriter, r *http.Request, appName, tab string, cause error,
) {
	status := http.StatusUnprocessableEntity
	if errors.Is(cause, app.ErrNotFound) {
		status = http.StatusNotFound
	}

	a, err := s.apps.Get(r.Context(), identity.MustFromContext(r.Context()).ID, appName)
	if err != nil {
		http.Error(w, cause.Error(), status)
		return
	}

	w.WriteHeader(status)
	s.render(w, r, AppDetail(s.detailWith(r, a, tab, "", cause.Error())))
}

// appActionNoticed re-renders a tab with something worth saying.
//
// The counterpart to appActionFailed, for an action that succeeded and left
// work for the person: adding a domain changes no routing until they create a
// DNS record, and a bare redirect would leave them to work that out.
func (s *Server) appActionNoticed(
	w http.ResponseWriter, r *http.Request, appName, tab, notice string,
) {
	a, err := s.apps.Get(r.Context(), identity.MustFromContext(r.Context()).ID, appName)
	if err != nil {
		http.Redirect(w, r, "/apps/"+appName+"/"+tab, http.StatusSeeOther)
		return
	}
	s.render(w, r, AppDetail(s.detailWith(r, a, tab, notice, "")))
}

// detailBase is the one place an app page's install-wide capabilities are set.
//
// Every builder of AppDetailData starts here. The canvas panel once built its
// own literal and left CanPush out, which hid "Deploy on push" and "Deploy key"
// on every repository app with nothing to say they were missing — the
// capability existed, the API minted keys, and the dashboard showed neither.
func (s *Server) detailBase(a app.App, tab string) AppDetailData {
	return AppDetailData{
		App:        a,
		Tab:        tab,
		CanPush:    s.pushes != nil,
		WebhookURL: s.baseURL + "/webhooks/github",
		Backups:    s.backups != nil,
	}
}

// detailWith builds the tab's data around a message.
//
// The routing is loaded here as well as on the ordinary render: a refusal that
// dropped the domains panel would answer "that name is taken" on a page with
// nowhere to see the domains.
func (s *Server) detailWith(
	r *http.Request, a app.App, tab, notice, fail string,
) AppDetailData {
	d := s.detailBase(a, tab)
	d.Notice, d.Error = notice, fail
	if s.nets != nil {
		if n, err := s.nets.Networking(r.Context(), a.OwnerID, a.Name); err == nil {
			d.Net = n
		}
	}
	return d
}
