package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kingzion24/ozymandis/internal/account"
	"github.com/kingzion24/ozymandis/internal/alert"
	"github.com/kingzion24/ozymandis/internal/identity"
	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

type fakeAlerts struct {
	list  []alert.Destination
	calls []string
	err   error
}

func (f *fakeAlerts) List(context.Context, string) ([]alert.Destination, error) { return f.list, nil }

func (f *fakeAlerts) Add(_ context.Context, owner, kind, name, target string, deploys, backups bool) error {
	f.calls = append(f.calls, strings.Join([]string{"add", owner, kind, name, target}, " "))
	if !deploys || backups {
		f.calls = append(f.calls, "wrong events")
	}
	return f.err
}

func (f *fakeAlerts) Delete(_ context.Context, owner string, id uuid.UUID) error {
	f.calls = append(f.calls, "delete "+owner+" "+id.String())
	return f.err
}

func (f *fakeAlerts) Test(_ context.Context, owner string, id uuid.UUID) error {
	f.calls = append(f.calls, "test "+owner+" "+id.String())
	return f.err
}

func alertServer(t *testing.T, a Alerts, role account.Role) http.Handler {
	t.Helper()
	const team = "alert-team"
	s, err := New(Options{
		Orchestrator:    orchestrator.NewNoop(),
		Apps:            newFakeApps(sampleApp(team, "web")),
		Identity:        identity.NewSingleOwner(identity.Owner{ID: team}),
		Accounts:        &roledAccounts{fakeAccounts: &fakeAccounts{}, team: team, role: role},
		Mailer:          &fakeMailer{},
		BaseURL:         "https://ozymandis.test",
		BootstrapTeamID: team,
		Alerts:          a,
		MailTransport:   "log",
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s.Handler()
}

func TestTheAlertsPage(t *testing.T) {
	id := uuid.New()
	f := &fakeAlerts{list: []alert.Destination{{
		ID: id, Kind: alert.Webhook, Name: "#deploys", Host: "hooks.slack.com", Deploys: true,
		LastError: "it answered 404 Not Found",
	}}}
	h := alertServer(t, f, account.RoleAdmin)

	body := do(h, signedIn(http.MethodGet, "/settings/alerts")).Body.String()
	for _, want := range []string{"#deploys", "hooks.slack.com", "404 Not Found", "no mail relay", "/" + id.String() + "/test"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not show %q", want)
		}
	}
	if !strings.Contains(do(h, signedIn(http.MethodGet, "/settings")).Body.String(), `href="/settings/alerts"`) {
		t.Error("nothing links to the page")
	}

	do(h, signedInForm(http.MethodPost, "/settings/alerts", "kind=email&name=ops&target=a%40example.test&deploys=on"))
	do(h, signedInForm(http.MethodPost, "/settings/alerts/"+id.String()+"/test", ""))
	do(h, signedInForm(http.MethodPost, "/settings/alerts/"+id.String()+"/delete", ""))
	want := []string{
		"add alert-team email ops a@example.test",
		"test alert-team " + id.String(), "delete alert-team " + id.String(),
	}
	if strings.Join(f.calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}

	// The real error, which is what the test button is for.
	f.err = errors.New("it answered 410 Gone")
	rec := do(h, signedInForm(http.MethodPost, "/settings/alerts/"+id.String()+"/test", ""))
	if to, _ := url.QueryUnescape(rec.Header().Get("Location")); !strings.Contains(to, "410 Gone") {
		t.Errorf("sent to %q, want the error", to)
	}
	if rec := do(h, signedInForm(http.MethodPost, "/settings/alerts/nonsense/test", "")); rec.Code != http.StatusNotFound {
		t.Errorf("an id that is not one: %d", rec.Code)
	}
}

// Where alerts go is a credential, and a member cannot change it or use it.
func TestAlertsAreForAdmins(t *testing.T) {
	f := &fakeAlerts{}
	h := alertServer(t, f, account.RoleMember)
	for _, r := range []*http.Request{
		signedIn(http.MethodGet, "/settings/alerts"),
		signedInForm(http.MethodPost, "/settings/alerts", "kind=email&name=ops&target=a%40example.test&deploys=on"),
		signedInForm(http.MethodPost, "/settings/alerts/"+uuid.NewString()+"/test", ""),
		signedInForm(http.MethodPost, "/settings/alerts/"+uuid.NewString()+"/delete", ""),
	} {
		if rec := do(h, r); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: %d, want 403", r.Method, r.URL.Path, rec.Code)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %q", f.calls)
	}
}

// Without a secret key there is no service, so there is no page to offer.
func TestWithoutAKeyThereIsNoAlertsPage(t *testing.T) {
	h := alertServer(t, nil, account.RoleOwner)
	if rec := do(h, signedIn(http.MethodGet, "/settings/alerts")); rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if strings.Contains(do(h, signedIn(http.MethodGet, "/settings")).Body.String(), "/settings/alerts") {
		t.Error("the page is linked to and does not exist")
	}
}
