// Package alert tells a team that a deploy or a backup failed, by email or by
// posting to a chat webhook.
//
// Whoever notices the failure raises an event and carries on. Nothing here can
// slow a deploy down or make one fail, which is why Raise returns nothing: a mail
// server that hangs is not a reason for a deploy to hang with it.
package alert

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kingzion24/ozymandis/internal/notify"
	"github.com/kingzion24/ozymandis/internal/secret"
	"github.com/kingzion24/ozymandis/internal/store/dbgen"
)

// Kind is what happened.
type Kind string

const (
	DeployFailed    Kind = "deploy.failed"
	DeployRecovered Kind = "deploy.recovered"
	BackupFailed    Kind = "backup.failed"
	BackupOverdue   Kind = "backup.overdue"
	BackupRecovered Kind = "backup.recovered"
)

// The two choices a destination has. Offered as pairs because a failure without
// its recovery leaves people wondering whether it is still broken.
var (
	DeployEvents = []Kind{DeployFailed, DeployRecovered}
	BackupEvents = []Kind{BackupFailed, BackupOverdue, BackupRecovered}
)

func (k Kind) recovery() bool { return k == DeployRecovered || k == BackupRecovered }

func (k Kind) headline(app string) string {
	switch k {
	case DeployFailed:
		return "Deploying " + app + " failed"
	case DeployRecovered:
		return app + " deploys again"
	case BackupFailed:
		return "Backing up " + app + " failed"
	case BackupOverdue:
		return app + " has not been backed up on time"
	case BackupRecovered:
		return app + " is being backed up again"
	}
	return string(k) + ": " + app
}

// Event is one thing that happened to one app.
type Event struct {
	OwnerID string
	Kind    Kind
	App     string

	// Key names what is failing, so that it is said once. The events that
	// describe one thing share it, the recovery included.
	Key string

	// Reason is shown to people. It must not hold a build log, a variable or a
	// secret; the callers pass the message a deployment's history already shows.
	Reason string
	At     time.Time
}

// Destination is somewhere a team is told. The address itself is not here: Host
// is all of a webhook's address that is shown once it is saved.
type Destination struct {
	ID        uuid.UUID
	Kind      string
	Name      string
	Host      string
	Deploys   bool
	Backups   bool
	LastError string
}

const (
	Email   = "email"
	Webhook = "webhook"
)

// ErrNotFound is a destination that this team does not have.
var ErrNotFound = errors.New("alert: no such destination")

const (
	eventQueue      = 256
	deliveryQueue   = 256
	deliveryWorkers = 4
	attempts        = 3
	attemptTimeout  = 10 * time.Second
	storeTimeout    = 5 * time.Second
	maxReason       = 600
)

// Service records what is failing and tells people about it.
type Service struct {
	q       *dbgen.Queries
	keeper  *secret.Keeper
	mailer  notify.Mailer
	poster  poster
	log     *slog.Logger
	baseURL string

	events     chan Event
	deliveries chan delivery

	// retryWait is a field so that a test does not wait it out.
	retryWait time.Duration
}

type delivery struct {
	to   dbgen.AlertDestination
	text message
}

// New returns a service that does nothing until Run is called.
func New(
	pool *pgxpool.Pool, keeper *secret.Keeper, mailer notify.Mailer, baseURL string, log *slog.Logger,
) *Service {
	return &Service{
		q: dbgen.New(pool), keeper: keeper, mailer: mailer, poster: newPoster(),
		log: log, baseURL: strings.TrimRight(baseURL, "/"),
		events: make(chan Event, eventQueue), deliveries: make(chan delivery, deliveryQueue),
		retryWait: 2 * time.Second,
	}
}

// Raise reports an event. It never blocks: with the queue full, which takes a
// database that has stopped answering, the event is dropped and logged.
func (s *Service) Raise(e Event) {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	select {
	case s.events <- e:
	default:
		s.log.Warn("an alert was dropped, because too many are waiting",
			slog.String("event", string(e.Kind)), slog.String("app", e.App))
	}
}

// Run delivers until the context is cancelled.
//
// One goroutine decides what is news, in the order things happened, so that a
// recovery cannot overtake its failure. Several deliver, so that one destination
// that hangs does not hold up the others.
func (s *Service) Run(ctx context.Context) {
	for range deliveryWorkers {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case d := <-s.deliveries:
					s.deliver(ctx, d)
				}
			}
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-s.events:
			if err := s.record(ctx, e); err != nil {
				s.log.Error("record an alert",
					slog.String("event", string(e.Kind)), slog.String("app", e.App),
					slog.String("error", err.Error()))
			}
		}
	}
}

// record decides whether an event is news and queues it for whoever wants it.
func (s *Service) record(ctx context.Context, e Event) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()

	to, err := s.q.ListAlertDestinationsForEvent(ctx, dbgen.ListAlertDestinationsForEventParams{
		OwnerID: e.OwnerID, Event: string(e.Kind),
	})
	if err != nil {
		return err
	}

	if e.Kind.recovery() {
		// Recorded whoever is listening. Left failing, the next failure would
		// look like the same one and not be said.
		_, err = s.q.RecordAlertRecovered(ctx, dbgen.RecordAlertRecoveredParams{
			OwnerID: e.OwnerID, Key: e.Key,
		})
	} else {
		if len(to) == 0 {
			// Not recorded, so that somebody who adds a destination now hears
			// about what is already failing.
			return nil
		}
		_, err = s.q.RecordAlertFailing(ctx, dbgen.RecordAlertFailingParams{
			OwnerID: e.OwnerID, Key: e.Key, Status: string(e.Kind),
		})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // not news
	}
	if err != nil {
		return err
	}

	text := s.compose(e)
	for _, d := range to {
		select {
		case s.deliveries <- delivery{to: d, text: text}:
		default:
			s.log.Warn("an alert was dropped, because deliveries are not getting through",
				slog.String("event", string(e.Kind)), slog.String("app", e.App),
				slog.String("destination", d.Name))
		}
	}
	return nil
}

// deliver tries a destination a few times and notes how it went.
func (s *Service) deliver(ctx context.Context, d delivery) {
	var err error
	for i := range attempts {
		if i > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(s.retryWait << (i - 1)):
			}
		}
		if err = s.attempt(ctx, d.to, d.text); err == nil {
			break
		}
	}
	s.note(ctx, d.to, err)
}

func (s *Service) attempt(ctx context.Context, d dbgen.AlertDestination, m message) error {
	target, err := s.keeper.Open(d.TargetSealed)
	if err != nil {
		return errors.New("its address cannot be read, which means OZYMANDIS_SECRET_KEY " +
			"has changed — delete it and add it again")
	}
	ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	if d.Kind == Email {
		return s.mailer.Send(ctx, notify.Message{To: target, Subject: m.subject, TextBody: m.body})
	}
	return s.poster.post(ctx, target, m)
}

// note stores a delivery's outcome where the settings page shows it.
func (s *Service) note(ctx context.Context, d dbgen.AlertDestination, err error) {
	text := ""
	if err != nil {
		text = err.Error()
		s.log.Warn("could not deliver an alert",
			slog.String("destination", d.Name), slog.String("error", text))
	}
	if text == d.LastError {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	if err := s.q.SetAlertDestinationError(ctx, dbgen.SetAlertDestinationErrorParams{
		OwnerID: d.OwnerID, ID: d.ID, LastError: text,
	}); err != nil {
		s.log.Warn("could not record how an alert's delivery went", slog.String("error", err.Error()))
	}
}

// Test sends a message now and reports how it went.
func (s *Service) Test(ctx context.Context, ownerID string, id uuid.UUID) error {
	d, err := s.q.GetAlertDestination(ctx, dbgen.GetAlertDestinationParams{OwnerID: ownerID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("alert: read destination: %w", err)
	}
	err = s.attempt(ctx, d, message{
		subject: "Ozymandis: a test",
		body: "This is a test from Ozymandis. Failed deploys and backups will be " +
			"reported here.",
	})
	s.note(ctx, d, err)
	return err
}

// List returns a team's destinations.
func (s *Service) List(ctx context.Context, ownerID string) ([]Destination, error) {
	rows, err := s.q.ListAlertDestinations(ctx, ownerID)
	if err != nil {
		return nil, fmt.Errorf("alert: list destinations: %w", err)
	}
	out := make([]Destination, 0, len(rows))
	for _, r := range rows {
		out = append(out, Destination{
			ID: r.ID, Kind: r.Kind, Name: r.Name, Host: s.shown(r), LastError: r.LastError,
			Deploys: slices.Contains(r.Events, string(DeployFailed)),
			Backups: slices.Contains(r.Events, string(BackupFailed)),
		})
	}
	return out, nil
}

// shown is as much of an address as may be displayed: all of an email address,
// and only the host of a webhook, because the rest of that is the credential.
func (s *Service) shown(d dbgen.AlertDestination) string {
	target, err := s.keeper.Open(d.TargetSealed)
	if err != nil {
		return "unreadable"
	}
	if d.Kind == Email {
		return target
	}
	u, err := url.Parse(target)
	if err != nil {
		return "unreadable"
	}
	return u.Hostname()
}

// Add saves a destination.
func (s *Service) Add(
	ctx context.Context, ownerID, kind, name, target string, deploys, backups bool,
) error {
	name, target = strings.TrimSpace(name), strings.TrimSpace(target)
	var events []string
	if deploys {
		events = appendKinds(events, DeployEvents)
	}
	if backups {
		events = appendKinds(events, BackupEvents)
	}
	switch {
	case name == "":
		return errors.New("give it a name")
	case len(events) == 0:
		return errors.New("choose at least one thing to be told about")
	case kind == Email:
		a, err := mail.ParseAddress(target)
		if err != nil || a.Address != target {
			return errors.New("that is not an email address")
		}
	case kind == Webhook:
		if err := checkWebhook(ctx, target); err != nil {
			return err
		}
	default:
		return errors.New("choose email or webhook")
	}

	sealed, err := s.keeper.Seal(target)
	if err != nil {
		return fmt.Errorf("alert: seal the address: %w", err)
	}
	if _, err := s.q.CreateAlertDestination(ctx, dbgen.CreateAlertDestinationParams{
		OwnerID: ownerID, Kind: kind, Name: name, TargetSealed: sealed, Events: events,
	}); err != nil {
		return fmt.Errorf("alert: save destination: %w", err)
	}
	return nil
}

func appendKinds(to []string, kinds []Kind) []string {
	for _, k := range kinds {
		to = append(to, string(k))
	}
	return to
}

// Delete removes a destination.
func (s *Service) Delete(ctx context.Context, ownerID string, id uuid.UUID) error {
	n, err := s.q.DeleteAlertDestination(ctx, dbgen.DeleteAlertDestinationParams{OwnerID: ownerID, ID: id})
	if err != nil {
		return fmt.Errorf("alert: delete destination: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

type message struct{ subject, body string }

func (s *Service) compose(e Event) message {
	var b strings.Builder
	b.WriteString(e.Kind.headline(e.App) + ".\n")
	if r := clip(e.Reason); r != "" {
		b.WriteString("\n" + r + "\n")
	}
	b.WriteString("\n" + e.At.UTC().Format("2 January 2006, 15:04 UTC"))
	if s.baseURL != "" {
		b.WriteString("\n" + s.baseURL + "/apps/" + url.PathEscape(e.App))
	}
	return message{subject: "Ozymandis: " + e.Kind.headline(e.App), body: b.String()}
}

// clip keeps a reason to a length a chat message takes.
func clip(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > maxReason {
		return string(r[:maxReason]) + "…"
	}
	return s
}
