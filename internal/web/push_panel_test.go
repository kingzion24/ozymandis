package web

import (
	"context"
	"strings"
	"testing"

	"github.com/kingzion24/ozymandis/internal/app"
)

// stubPushes is a Pushes that records nothing; its presence is the capability.
type stubPushes struct{}

func (stubPushes) SetAutoDeploy(context.Context, string, string, bool) (string, error) {
	return "", nil
}

func (stubPushes) GenerateDeployKey(context.Context, string, string) (app.DeployKey, error) {
	return app.DeployKey{}, nil
}

func pushableApp() app.App {
	a := sampleApp("owner-1", "gate")
	a.Source = app.SourceGit
	a.Repo = app.Repo{URL: "ssh://git@github.com/you/repo.git", Branch: "deploy"}
	return a
}

// The Settings tab most people reach is the canvas panel, and it must offer the
// push panels when the install can hold their credentials. It once built its
// data without CanPush, so both panels vanished on every repository app while
// the API went on minting keys for them.
func TestTheSettingsTabOffersDeployOnPushForARepositoryApp(t *testing.T) {
	h := testServer(t, Options{
		Apps:    newFakeApps(pushableApp()),
		Pushes:  stubPushes{},
		BaseURL: "https://oz.example.com",
	})

	body := get(t, h, "/apps/gate/settings").Body.String()
	for _, want := range []string{
		"Deploy on push",
		"Deploy key",
		"https://oz.example.com/webhooks/github",
		"deploy</code>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the settings tab does not show %q", want)
		}
	}
}

// Without a way to seal the webhook secret and the deploy key the install
// declines to offer them, and the panels stay away rather than failing on save.
func TestTheSettingsTabHidesPushPanelsWhenTheInstallCannotHoldThem(t *testing.T) {
	h := testServer(t, Options{Apps: newFakeApps(pushableApp())})

	body := get(t, h, "/apps/gate/settings").Body.String()
	if strings.Contains(body, "Deploy on push") {
		t.Error("deploy on push is offered on an install that cannot seal its secret")
	}
}

// An image app has no repository to push to, so there is nothing to offer.
func TestTheSettingsTabHidesPushPanelsForAnImageApp(t *testing.T) {
	h := testServer(t, Options{
		Apps:   newFakeApps(sampleApp("owner-1", "web")),
		Pushes: stubPushes{},
	})

	body := get(t, h, "/apps/web/settings").Body.String()
	if strings.Contains(body, "Deploy on push") {
		t.Error("deploy on push is offered on an app with no repository")
	}
}
