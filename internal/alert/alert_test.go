package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kingzion24/ozymandis/internal/notify"
	"github.com/kingzion24/ozymandis/internal/secret"
	"github.com/kingzion24/ozymandis/internal/store"
	"github.com/kingzion24/ozymandis/internal/store/dbgen"
)

type outbox struct {
	mu   sync.Mutex
	sent []notify.Message
	err  error
	hang chan struct{}
}

func (o *outbox) Send(ctx context.Context, m notify.Message) error {
	if o.hang != nil && strings.HasPrefix(m.To, "slow") {
		select {
		case <-o.hang:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return o.err
	}
	o.sent = append(o.sent, m)
	return nil
}

func (o *outbox) messages() []notify.Message {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]notify.Message(nil), o.sent...)
}

type rig struct {
	*Service
	t    *testing.T
	pool *pgxpool.Pool
	box  *outbox
	logs *bytes.Buffer
}

func newRig(t *testing.T, owners ...string) *rig {
	t.Helper()
	dsn := os.Getenv("OZYMANDIS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set OZYMANDIS_TEST_DATABASE_URL to run alert tests")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	purge := func() {
		for _, o := range owners {
			pool.Exec(context.Background(), "DELETE FROM teams WHERE id = $1", o) //nolint:errcheck
		}
	}
	purge()
	t.Cleanup(func() { purge(); pool.Close() })
	for _, o := range owners {
		if _, err := dbgen.New(pool).CreateTeamRow(ctx, dbgen.CreateTeamRowParams{ID: o, DisplayName: o}); err != nil {
			t.Fatal(err)
		}
	}
	r := &rig{t: t, pool: pool, box: &outbox{}, logs: &bytes.Buffer{}}
	r.Service = r.another()
	return r
}

// another is a second process over the same database.
func (r *rig) another() *Service {
	keeper, err := secret.NewKeeper("0wS4iJqiUG3DQ3f5Pew+7Za6uxjBhuRkYHI7TvQ4e10=")
	if err != nil {
		r.t.Fatal(err)
	}
	s := New(r.pool, keeper, r.box, "https://oz.example.test/", slog.New(slog.NewTextHandler(r.logs, nil)))
	s.retryWait = time.Millisecond
	return s
}

func (r *rig) email(owner, to string) {
	r.t.Helper()
	if err := r.Add(context.Background(), owner, Email, to, to, true, true); err != nil {
		r.t.Fatal(err)
	}
}

// happen records events on s, one after another, and delivers what they caused.
func (r *rig) happen(s *Service, events ...Event) {
	r.t.Helper()
	for _, e := range events {
		if err := s.record(context.Background(), e); err != nil {
			r.t.Fatal(err)
		}
	}
	for {
		select {
		case d := <-s.deliveries:
			s.deliver(context.Background(), d)
		default:
			return
		}
	}
}

func (r *rig) want(n int, when string) {
	r.t.Helper()
	if got := len(r.box.messages()); got != n {
		r.t.Fatalf("%s: %d messages, want %d: %+v", when, got, n, r.box.messages())
	}
}

func deploy(owner string, k Kind) Event {
	return Event{OwnerID: owner, Kind: k, App: "web", Key: "deploy:1", Reason: "the build failed", At: time.Now()}
}

func TestAFailureIsSaidOnceAndSoIsItsEnd(t *testing.T) {
	const o = "alert-once"
	r := newRig(t, o)
	r.email(o, "ops@example.test")

	r.happen(r.Service, deploy(o, DeployRecovered))
	r.want(0, "a success with no failure before it")

	r.happen(r.Service, deploy(o, DeployFailed), deploy(o, DeployFailed))
	r.want(1, "failing twice")
	m := r.box.messages()[0]
	for _, want := range []string{"web", "the build failed", "https://oz.example.test/apps/web"} {
		if !strings.Contains(m.TextBody, want) {
			t.Errorf("the message does not say %q:\n%s", want, m.TextBody)
		}
	}
	// A restart, or another replica, knows it has been said.
	r.happen(r.another(), deploy(o, DeployFailed))
	r.want(1, "failing again after a restart")

	if _, err := r.pool.Exec(context.Background(),
		"UPDATE alert_state SET last_sent_at = now() - interval '25 hours' WHERE owner_id = $1", o); err != nil {
		t.Fatal(err)
	}
	r.happen(r.Service, deploy(o, DeployFailed), deploy(o, DeployFailed))
	r.want(2, "still failing a day later")

	r.happen(r.Service, deploy(o, DeployRecovered), deploy(o, DeployRecovered))
	r.want(3, "working again")
	r.happen(r.Service, deploy(o, DeployFailed))
	r.want(4, "failing anew")
}

// Two replicas look at the same backup at the same moment.
func TestReplicasNoticingTogetherSayItOnce(t *testing.T) {
	const o = "alert-replicas"
	r := newRig(t, o)
	r.email(o, "ops@example.test")
	var wg sync.WaitGroup
	services := make([]*Service, 8)
	for i := range services {
		services[i] = r.another()
		wg.Go(func() {
			if err := services[i].record(context.Background(), deploy(o, BackupFailed)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, s := range services {
		r.happen(s)
	}
	r.want(1, "eight replicas")
}

func TestATeamHearsOnlyAboutItsOwn(t *testing.T) {
	const a, b = "alert-team-a", "alert-team-b"
	r := newRig(t, a, b)
	r.email(a, "a@example.test")
	r.email(b, "b@example.test")
	r.happen(r.Service, deploy(a, DeployFailed))
	r.want(1, "team a's deploy")
	if to := r.box.messages()[0].To; to != "a@example.test" {
		t.Errorf("sent to %s", to)
	}

	ctx := context.Background()
	theirs, err := r.List(ctx, b)
	if err != nil || len(theirs) != 1 {
		t.Fatalf("list: %v %v", theirs, err)
	}
	if err := r.Delete(ctx, a, theirs[0].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleting another team's destination: %v", err)
	}
	if err := r.Test(ctx, a, theirs[0].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("testing another team's destination: %v", err)
	}
	if err := r.Test(ctx, a, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Errorf("testing one that does not exist: %v", err)
	}
	r.want(1, "after those")
}

// Somebody who adds a destination now hears about what is already failing, and
// a recovery nobody asked to hear about still counts.
func TestWhoIsListeningAndWhen(t *testing.T) {
	const o = "alert-listening"
	r := newRig(t, o)
	r.happen(r.Service, deploy(o, BackupFailed))
	r.email(o, "ops@example.test")
	r.happen(r.Service, deploy(o, BackupFailed))
	r.want(1, "a destination added after the failure began")

	if _, err := r.pool.Exec(context.Background(),
		"UPDATE alert_destinations SET events = '{backup.failed}' WHERE owner_id = $1", o); err != nil {
		t.Fatal(err)
	}
	r.happen(r.Service, deploy(o, BackupRecovered), deploy(o, BackupFailed))
	r.want(2, "failing again after a recovery nobody was told about")
}

// The whole point of the queue. Raise is what a deploy calls.
func TestADestinationThatHangsDelaysNobody(t *testing.T) {
	const o = "alert-hangs"
	r := newRig(t, o)
	r.box.hang = make(chan struct{})
	r.email(o, "slow@example.test")
	r.email(o, "quick@example.test")
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { r.Run(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()

	start := time.Now()
	r.Raise(deploy(o, DeployFailed))
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Errorf("raising took %s", d)
	}
	for end := time.Now().Add(5 * time.Second); len(r.box.messages()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the other destination waited for the one that hangs")
		}
	}
	// Nobody is reading the queue now, and it still does not block.
	idle := r.another()
	done := make(chan struct{})
	go func() {
		for range eventQueue + 10 {
			idle.Raise(deploy(o, DeployFailed))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("raising blocked on a full queue")
	}
	close(r.box.hang)
}

func TestAFailedDeliveryIsTriedAgainAndShown(t *testing.T) {
	const o = "alert-delivery"
	r := newRig(t, o)
	r.email(o, "ops@example.test")
	ctx := context.Background()
	r.box.err = errors.New("relay refused")
	r.happen(r.Service, deploy(o, DeployFailed))
	list, err := r.List(ctx, o)
	if err != nil || list[0].LastError != "relay refused" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := r.Test(ctx, o, list[0].ID); err == nil || err.Error() != "relay refused" {
		t.Errorf("a test reported %v, want the real error", err)
	}
	r.box.err = nil
	if err := r.Test(ctx, o, list[0].ID); err != nil {
		t.Error(err)
	}
	if list, _ = r.List(ctx, o); list[0].LastError != "" {
		t.Errorf("still shows %q after one that worked", list[0].LastError)
	}
}

// hook is a destination on this machine, reached by a client that allows it.
func (r *rig) hook(owner string, h http.HandlerFunc) (Destination, string, func()) {
	r.t.Helper()
	srv := httptest.NewTLSServer(h)
	r.t.Cleanup(srv.Close)
	client := newClient(nil)
	client.Transport.(*http.Transport).TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	r.poster = poster{client: client}
	target := srv.URL + "/services/T000/secret-part"
	sealed, err := r.keeper.Seal(target)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.q.CreateAlertDestination(context.Background(), dbgen.CreateAlertDestinationParams{
		OwnerID: owner, Kind: Webhook, Name: "chat", TargetSealed: sealed, Events: []string{string(DeployFailed)},
	}); err != nil {
		r.t.Fatal(err)
	}
	list, err := r.List(context.Background(), owner)
	if err != nil {
		r.t.Fatal(err)
	}
	return list[0], target, srv.Close
}

func TestAWebhookGetsWhatSlackAndDiscordRead(t *testing.T) {
	const o = "alert-webhook"
	r := newRig(t, o)
	var got struct{ Text, Content string }
	r.hook(o, func(_ http.ResponseWriter, req *http.Request) {
		if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
			t.Error(err)
		}
	})
	e := deploy(o, DeployFailed)
	e.Reason = "no such image <!channel>"
	r.happen(r.Service, e)
	if !strings.Contains(got.Content, "Deploying web failed") || !strings.Contains(got.Text, "Deploying web failed") {
		t.Errorf("got %+v", got)
	}
	if strings.Contains(got.Text, "<!channel>") {
		t.Error("a reason can notify a whole Slack channel")
	}
}

// Its address is the credential, and an HTTP client puts addresses in its errors.
func TestAWebhooksAddressIsNeverShown(t *testing.T) {
	const o = "alert-secret"
	r := newRig(t, o)
	d, target, stop := r.hook(o, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("internal details")) //nolint:errcheck
	})
	ctx := context.Background()
	err := r.Test(ctx, o, d.ID)
	if err == nil || !strings.Contains(err.Error(), "404") || strings.Contains(err.Error(), "internal details") {
		t.Errorf("err = %v, want the status and not the body", err)
	}
	stop() // and now nothing answers, which is an error with the address in it
	if err := r.Test(ctx, o, d.ID); err == nil || strings.Contains(err.Error(), "secret-part") {
		t.Errorf("err = %v, want one without the address", err)
	}
	r.poster = newPoster() // this machine is not the public internet
	if err := r.Test(ctx, o, d.ID); !errors.Is(err, errNotPublic) {
		t.Errorf("err = %v, want a refusal", err)
	}
	r.happen(r.Service, deploy(o, DeployFailed))

	var row string
	if err := r.pool.QueryRow(ctx,
		"SELECT d::text || encode(target_sealed, 'escape') FROM alert_destinations d WHERE owner_id = $1", o).Scan(&row); err != nil {
		t.Fatal(err)
	}
	for where, text := range map[string]string{"the database": row, "the log": r.logs.String(), "the page": d.Host + d.LastError} {
		if strings.Contains(text, "secret-part") || strings.Contains(text, target) {
			t.Errorf("%s shows the webhook's address: %s", where, text)
		}
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	const o = "alert-redirect"
	r := newRig(t, o)
	followed := false
	d, _, _ := r.hook(o, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/elsewhere" {
			followed = true
			return
		}
		http.Redirect(w, req, "/elsewhere", http.StatusTemporaryRedirect)
	})
	if err := r.Test(context.Background(), o, d.ID); err == nil || followed {
		t.Errorf("err = %v, followed = %t", err, followed)
	}
}

// Checked when connecting, on the address the name turned out to have. A name
// that was public when it was saved is what this is for.
func TestOnlyPublicAddressesAreConnectedTo(t *testing.T) {
	for addr, want := range map[string]bool{
		"93.184.216.34": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.100.1.1": false, "0.0.0.0": false, "224.0.0.1": false,
		"255.255.255.255": false, "::1": false, "::": false, "fe80::1": false, "fd00::1": false,
		"::ffff:10.0.0.1": false, "64:ff9b::a00:1": false, "2002:a00:1::": false,
	} {
		err := publicOnly("tcp", netip.AddrPortFrom(netip.MustParseAddr(addr), 443).String(), nil)
		if (err == nil) != want {
			t.Errorf("%s: allowed = %t, want %t", addr, err == nil, want)
		}
	}

	// And it is asked at each connection: here a name resolves to this machine.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a request reached this machine")
	}))
	defer srv.Close()
	target := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	if err := newPoster().post(context.Background(), target, message{body: "x"}); !errors.Is(err, errNotPublic) {
		t.Errorf("err = %v, want a refusal", err)
	}
	var _ func(string, string, syscall.RawConn) error = publicOnly
}

func TestWhatCannotBeADestination(t *testing.T) {
	const o = "alert-invalid"
	r := newRig(t, o)
	for name, c := range map[string]struct {
		kind, name, target string
		about              bool
		want               string
	}{
		"plain http":      {Webhook, "x", "http://example.com/hook", true, "https://"},
		"a private host":  {Webhook, "x", "https://192.168.1.10/hook", true, "public internet"},
		"this machine":    {Webhook, "x", "https://localhost/hook", true, "public internet"},
		"not an address":  {Webhook, "x", "hook", true, "not a web address"},
		"not an email":    {Email, "x", "ops", true, "not an email"},
		"two emails":      {Email, "x", "Ops <a@example.test>", true, "not an email"},
		"no name":         {Email, " ", "a@example.test", true, "name"},
		"nothing to say":  {Email, "x", "a@example.test", false, "at least one"},
		"an unknown kind": {"pigeon", "x", "a@example.test", true, "email or webhook"},
	} {
		err := r.Add(context.Background(), o, c.kind, c.name, c.target, c.about, false)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, c.want)
		}
	}
	if list, _ := r.List(context.Background(), o); len(list) != 0 {
		t.Errorf("saved %+v", list)
	}
}
