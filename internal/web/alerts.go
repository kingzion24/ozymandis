package web

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/kingzion24/ozymandis/internal/alert"
	"github.com/kingzion24/ozymandis/internal/identity"
)

// Alerts is where a team is told that something failed.
type Alerts interface {
	List(ctx context.Context, ownerID string) ([]alert.Destination, error)
	Add(ctx context.Context, ownerID, kind, name, target string, deploys, backups bool) error
	Delete(ctx context.Context, ownerID string, id uuid.UUID) error
	Test(ctx context.Context, ownerID string, id uuid.UUID) error
}

// AlertsData is the alerts page.
type AlertsData struct {
	Destinations []alert.Destination

	// NoMail is an install with no relay, where an email goes to the log.
	NoMail bool

	Notice string
	Error  string
}

const alertsPath = "/settings/alerts"

func (s *Server) alertsPage(w http.ResponseWriter, r *http.Request) {
	d := AlertsData{
		NoMail: s.mailTransport == "log",
		Notice: r.URL.Query().Get("notice"),
		Error:  r.URL.Query().Get("error"),
	}
	list, err := s.alerts.List(r.Context(), identity.MustFromContext(r.Context()).ID)
	if err != nil {
		s.log.Error("list alert destinations", slog.String("error", err.Error()))
		d.Error = "Could not read where alerts are sent."
	}
	d.Destinations = list
	s.render(w, r, AlertsPage(d))
}

func (s *Server) alertAdd(w http.ResponseWriter, r *http.Request) {
	err := s.alerts.Add(r.Context(), identity.MustFromContext(r.Context()).ID,
		r.FormValue("kind"), r.FormValue("name"), r.FormValue("target"),
		r.FormValue("deploys") == "on", r.FormValue("backups") == "on")
	if err != nil {
		s.redirectWith(w, r, alertsPath, "error", err.Error())
		return
	}
	s.redirectWith(w, r, alertsPath, "notice", "Added. Send a test to check that it arrives.")
}

func (s *Server) alertTest(w http.ResponseWriter, r *http.Request) {
	s.alertAction(w, r, s.alerts.Test, "The test was accepted. Check that it arrived.")
}

func (s *Server) alertDelete(w http.ResponseWriter, r *http.Request) {
	s.alertAction(w, r, s.alerts.Delete, "Deleted.")
}

func (s *Server) alertAction(
	w http.ResponseWriter, r *http.Request,
	do func(context.Context, string, uuid.UUID) error, done string,
) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := do(r.Context(), identity.MustFromContext(r.Context()).ID, id); err != nil {
		s.redirectWith(w, r, alertsPath, "error", err.Error())
		return
	}
	s.redirectWith(w, r, alertsPath, "notice", done)
}

// alertsAbout words what a destination is told about.
func alertsAbout(d alert.Destination) string {
	switch {
	case d.Deploys && d.Backups:
		return "deploys and backups"
	case d.Deploys:
		return "deploys"
	}
	return "backups"
}
