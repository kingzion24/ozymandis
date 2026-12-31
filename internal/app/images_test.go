package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kingzion24/ozymandis/internal/registry"
)

// memoryRegistry holds which image each reference names.
type memoryRegistry struct {
	fakeImages
	mu      sync.Mutex
	images  map[string]string
	refuses error              // what deleting answers
	fails   map[string]error   // what looking one up answers
	looking func(image string) // called when one is looked up
	deletes int
}

func (m *memoryRegistry) Settings(context.Context) (registry.Settings, error) {
	return registry.Settings{Host: "registry.test"}, nil
}

func (m *memoryRegistry) Digest(_ context.Context, image string) (string, error) {
	if m.looking != nil {
		m.looking(image)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.fails[image]; err != nil {
		return "", err
	}
	if d, ok := m.images[image]; ok {
		return d, nil
	}
	return "", registry.ErrImageGone
}

// DeleteImage removes every tag of the digest, as a registry does.
func (m *memoryRegistry) DeleteImage(_ context.Context, _, digest string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refuses != nil {
		return m.refuses
	}
	m.deletes++
	for image, d := range m.images {
		if d == digest {
			delete(m.images, image)
		}
	}
	return nil
}

func (m *memoryRegistry) has(image string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.images[image]
	return ok
}

type imageRig struct {
	*rollbackRig
	reg  *memoryRegistry
	logs *bytes.Buffer
	ids  map[string]uuid.UUID // the deployment that put each image live
}

func newImageRig(t *testing.T) *imageRig {
	r := &imageRig{newRollbackRig(t), &memoryRegistry{images: map[string]string{}, fails: map[string]error{}}, &bytes.Buffer{}, map[string]uuid.UUID{}}
	r.s.images, r.s.opts.PruneImages = r.reg, true
	r.s.log = slog.New(slog.NewTextHandler(r.logs, nil))
	return r
}

// ships puts n versions live, one after another.
func (r *imageRig) ships(n int) []string {
	r.t.Helper()
	var out []string
	for i := range n {
		image := r.ship(fmt.Sprintf("c%038d%d", i, len(r.reg.images)), 0)
		r.reg.images[image] = "digest of " + image
		r.ids[image] = r.history()[0].ID
		out = append(out, image)
	}
	return out
}

func (r *imageRig) prune() {
	r.t.Helper()
	if err := r.s.pruneImages(context.Background()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *imageRig) want(when string, images []string, there bool) {
	r.t.Helper()
	for i, image := range images {
		if r.reg.has(image) != there {
			r.t.Errorf("%s: image %d is there = %t, want %t", when, i+1, !there, there)
		}
	}
}

func TestOldImagesGoAndEveryListedRollbackWorks(t *testing.T) {
	r := newImageRig(t)
	images := r.ships(imagesKept + 3)
	r.prune()
	r.want("older than the last ten", images[:3], false)
	r.want("the last ten", images[3:], true)

	offered := 0
	for _, d := range r.history() {
		if !d.CanRollback {
			continue
		}
		offered++
		if !r.reg.has(d.Image) {
			t.Errorf("%s is offered to go back to, and its image is gone", d.Image)
		}
		if _, err := r.rollback(d.ID); err != nil {
			t.Errorf("going back to a version that is offered: %v", err)
		}
	}
	if offered != imagesKept-1 {
		t.Errorf("%d versions are offered, want %d", offered, imagesKept-1)
	}
	_, err := r.rollback(r.ids[images[0]])
	if !errors.Is(err, ErrCannotRollBack) || !strings.Contains(err.Error(), "removed from the registry") {
		t.Errorf("going back to a removed version: %v", err)
	}

	// Nothing is looked for twice.
	before := r.reg.deletes
	r.prune()
	if r.reg.deletes != before {
		t.Error("a second pass deleted again")
	}
}

// Two tags of one image. The registry deletes images and not tags, so removing
// the old one takes the one in use along.
func TestAnImageInUseUnderAnotherTagIsKept(t *testing.T) {
	r := newImageRig(t)
	images := r.ships(imagesKept + 2)
	r.reg.images[images[0]] = r.reg.images[images[len(images)-1]]
	r.prune()
	r.want("the same image as the live one", images[:1], true)
	r.want("the live one", images[len(images)-1:], true)
	r.want("one that shares nothing", images[1:2], false)

	// And one whose twin cannot be looked up is not removed on a guess.
	more := r.ships(1)
	r.reg.fails[more[0]] = errors.New("503")
	if err := r.s.pruneImages(context.Background()); err == nil {
		t.Error("a registry in trouble is not mentioned")
	}
	r.want("not known to be unshared", images[2:3], true)
}

// What a pass set out to remove can be wanted by the time it gets there.
func TestARollbackDuringAPassKeepsItsImage(t *testing.T) {
	r := newImageRig(t)
	images := r.ships(imagesKept + 2)
	ctx := context.Background()

	done := make(chan error, 1)
	var going, wanted string
	var once sync.Once
	r.reg.looking = func(first string) {
		once.Do(func() { // the pass is at its first image, and holds the lock
			going, wanted = images[0], images[1]
			if first == wanted {
				going, wanted = wanted, going
			}
			go func() {
				_, err := r.rollback(r.ids[wanted])
				done <- err
			}()
			for range 500 {
				var waiting int
				if err := r.s.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
					AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting); err != nil {
					t.Error(err)
				}
				if waiting > 0 {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Error("the rollback does not wait for the pass")
		})
	}
	r.prune()
	if err := <-done; err != nil {
		t.Fatalf("rollback: %v", err)
	}
	r.want("nobody asked for it", []string{going}, false)
	r.want("what was rolled back to", []string{wanted}, true)
}

func TestARegistryThatDoesNotDelete(t *testing.T) {
	r := newImageRig(t)
	images := r.ships(imagesKept + 3)
	r.reg.refuses = registry.ErrDeleteUnsupported
	r.prune()
	r.want("not deleted", images, true)
	if n := strings.Count(r.logs.String(), "does not support deleting"); n != 1 {
		t.Errorf("said %d times, want once", n)
	}
	if _, err := r.rollback(r.ids[images[0]]); err != nil {
		t.Errorf("the image is still there, and going back to it: %v", err)
	}
}

func TestSwitchedOffItOnlySays(t *testing.T) {
	r := newImageRig(t)
	r.s.opts.PruneImages = false
	images := r.ships(imagesKept + 1)
	r.prune()
	r.want("switched off", images, true)
	if !strings.Contains(r.logs.String(), images[0]) || strings.Contains(r.logs.String(), "first=\"["+images[1]) {
		t.Errorf("the log does not say what would go: %s", r.logs)
	}
}

func TestADeletedAppsImagesGo(t *testing.T) {
	r := newImageRig(t)
	ctx := context.Background()
	images := r.ships(3)
	// Another app was pointed at one of them by hand.
	if _, err := r.s.Create(ctx, r.a.OwnerID, CreateInput{Name: "copy", Image: images[1], Replicas: 1, Port: 80}); err != nil {
		t.Fatal(err)
	}
	r.prune()
	r.want("before", images, true)
	if err := r.s.Delete(ctx, r.a.OwnerID, r.a.Name); err != nil {
		t.Fatal(err)
	}
	r.prune()
	r.want("the deleted app's", []string{images[0], images[2]}, false)
	r.want("what another app runs", images[1:2], true)
	if err := r.s.Delete(ctx, r.a.OwnerID, "copy"); err != nil {
		t.Fatal(err)
	}
	r.prune()
	r.want("once nothing runs it", images[1:2], false)
}

// An image that somebody else pushed to the same account.
func TestOtherPeoplesImagesAreNotTouched(t *testing.T) {
	r := newImageRig(t)
	r.ships(imagesKept + 1)
	theirs := "registry.test/somebody/else:v1"
	r.reg.images[theirs] = "their digest"
	r.prune()
	r.want("somebody else's", []string{theirs}, true)
}
