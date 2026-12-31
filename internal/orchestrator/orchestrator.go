// Package orchestrator defines the contract between Ozymandis's control plane and
// whatever actually runs workloads.
//
// SEAM 1 of 4. This interface is the primary extension point of the engine.
// The engine ships a single-cluster Kubernetes implementation (subpackage k8s)
// and a no-op implementation for tests. A wrapping application can supply its
// own — for example one that selects a cluster from a registry and applies
// per-owner scheduling — without the engine knowing anything about it.
//
// Two rules keep this seam usable:
//
//  1. No Kubernetes types appear in this package. Everything crossing the
//     boundary is a plain Go type defined here. An implementation backed by
//     something other than Kubernetes stays possible, and callers never import
//     client-go.
//  2. Naming policy lives with the caller, not the implementation. The caller
//     decides namespaces and resource names; implementations only apply them.
//     A wrapping layer needs different naming, and this is what lets it.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound is returned when a requested workload does not exist.
var ErrNotFound = errors.New("orchestrator: not found")

// OwnerID identifies who owns a resource.
//
// The engine runs with exactly one owner (see package identity). A wrapping
// application maps this to whatever its own principal is. The orchestrator
// never interprets the value: it labels resources with it and otherwise treats
// it as opaque.
type OwnerID string

// Ref uniquely identifies a workload.
type Ref struct {
	Owner     OwnerID
	Namespace string
	Name      string
}

func (r Ref) String() string { return fmt.Sprintf("%s/%s", r.Namespace, r.Name) }

// Validate checks that a Ref is well formed and safe to send to a cluster.
func (r Ref) Validate() error {
	if r.Owner == "" {
		return errors.New("ref: owner is required")
	}
	if err := ValidateDNSLabel("namespace", r.Namespace); err != nil {
		return err
	}
	return ValidateDNSLabel("name", r.Name)
}

// dnsLabel matches RFC 1123 DNS labels, which is what Kubernetes requires for
// most object names.
var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// hostRE matches a dotted DNS name. Deliberately strict: no scheme, no port,
// no path, no uppercase. Anything that arrives here in one of those shapes is
// a caller that has confused a URL with a hostname, and failing early is
// cheaper than an Ingress that silently never matches.
var hostRE = regexp.MustCompile(
	`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$`)

// ValidateDNSLabel reports whether s is a legal Kubernetes object name.
//
// Callers are expected to generate names rather than pass user input straight
// through, but this is the backstop: a name that reaches a cluster and collides
// with another owner's resource is the failure mode that matters most, so the
// check is here at the boundary rather than trusted to every caller.
func ValidateDNSLabel(field, s string) error {
	switch {
	case s == "":
		return fmt.Errorf("%s: is required", field)
	case len(s) > 63:
		return fmt.Errorf("%s: must be at most 63 characters, got %d", field, len(s))
	case !dnsLabel.MatchString(s):
		return fmt.Errorf("%s: %q must be a lowercase RFC 1123 label", field, s)
	}
	return nil
}

// NamespaceSpec describes an isolation boundary for one owner's workloads.
type NamespaceSpec struct {
	Owner OwnerID
	Name  string

	// Limits become a default LimitRange in the namespace, so a workload that
	// specifies no resources of its own still cannot run unbounded. Zero value
	// means DefaultLimits is used; it is deliberately not possible to create a
	// namespace with no limits at all.
	Limits ResourceLimits
}

// Validate checks the spec.
func (s NamespaceSpec) Validate() error {
	if s.Owner == "" {
		return errors.New("namespace spec: owner is required")
	}
	return ValidateDNSLabel("namespace", s.Name)
}

// ResourceLimits expresses CPU and memory bounds using Kubernetes quantity
// strings ("500m", "512Mi").
type ResourceLimits struct {
	// The limit given to a container that sets none: the most it may use.
	DefaultCPU    string
	DefaultMemory string

	// The request given to a container that sets none: what the scheduler
	// reserves for it, whether or not it is used.
	DefaultCPURequest    string
	DefaultMemoryRequest string

	MaxCPU    string // ceiling any single container may request
	MaxMemory string
}

// DefaultLimits is the fallback applied when a NamespaceSpec leaves Limits
// empty. Modest on purpose: a self-hoster running a single node should not have
// one runaway container evict everything else.
//
// The request is far below the limit because they answer different questions.
// One figure used to serve as both, 100m and 128Mi: a tenth of a core made an
// ordinary Node or Python app take minutes to start, and many were killed for
// memory before they had, which looks like a broken app. Raising that single
// figure instead would reserve a whole core per idle app, and a two-core
// server would fit about two.
//
// The cost is that limits can add up to more memory than the node has. When
// that much is really in use the kernel kills something, most likely a
// container well over its request — so an app that matters should be given a
// request that matches what it uses.
var DefaultLimits = ResourceLimits{
	DefaultCPU:           "1",
	DefaultMemory:        "512Mi",
	DefaultCPURequest:    "50m",
	DefaultMemoryRequest: "128Mi",
	MaxCPU:               "2",
	MaxMemory:            "4Gi",
}

// ParseCPUQuantity reads a Kubernetes CPU quantity — "500m" or "2" — as
// millicores.
//
// Not k8s.io/apimachinery's own parser: this package takes no Kubernetes
// dependency, by the rule at the top of this file, so any implementation —
// not only the Kubernetes one in the k8s subpackage — can validate a spec
// before doing anything with it. This covers what a person actually types;
// it is not a full implementation of the quantity grammar.
func ParseCPUQuantity(s string) (millicores int64, err error) {
	if s == "" {
		return 0, errors.New("empty")
	}
	if whole, ok := strings.CutSuffix(s, "m"); ok {
		n, err := strconv.ParseInt(whole, 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("%q is not a whole number of millicores", s)
		}
		return n, nil
	}
	cores, err := strconv.ParseFloat(s, 64)
	if err != nil || cores < 0 {
		return 0, fmt.Errorf("%q is not a cpu quantity — try \"500m\" or \"2\"", s)
	}
	return int64(cores * 1000), nil
}

// ParseMemoryQuantity reads a Kubernetes memory quantity — "512Mi", "2Gi", or
// a bare byte count — as bytes. Binary suffixes (Ki, Mi, Gi, Ti) are powers of
// 1024; decimal ones (K, M, G, T) are powers of 1000, matching Kubernetes.
//
// See ParseCPUQuantity for why this package parses its own rather than taking
// the apimachinery dependency.
func ParseMemoryQuantity(s string) (bytes int64, err error) {
	if s == "" {
		return 0, errors.New("empty")
	}
	units := []struct {
		suffix string
		factor int64
	}{
		{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40},
		{"K", 1_000}, {"M", 1_000_000}, {"G", 1_000_000_000}, {"T", 1_000_000_000_000},
	}
	for _, u := range units {
		if whole, ok := strings.CutSuffix(s, u.suffix); ok {
			n, err := strconv.ParseInt(whole, 10, 64)
			if err != nil || n < 0 {
				return 0, fmt.Errorf("%q is not a memory quantity — try \"512Mi\" or \"2Gi\"", s)
			}
			return n * u.factor, nil
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%q is not a memory quantity — try \"512Mi\" or \"2Gi\"", s)
	}
	return n, nil
}

// OrDefaults returns l, substituting DefaultLimits for any unset field.
func (l ResourceLimits) OrDefaults() ResourceLimits {
	if l.DefaultCPU == "" {
		l.DefaultCPU = DefaultLimits.DefaultCPU
	}
	if l.DefaultMemory == "" {
		l.DefaultMemory = DefaultLimits.DefaultMemory
	}
	if l.DefaultCPURequest == "" {
		l.DefaultCPURequest = DefaultLimits.DefaultCPURequest
	}
	if l.DefaultMemoryRequest == "" {
		l.DefaultMemoryRequest = DefaultLimits.DefaultMemoryRequest
	}
	if l.MaxCPU == "" {
		l.MaxCPU = DefaultLimits.MaxCPU
	}
	if l.MaxMemory == "" {
		l.MaxMemory = DefaultLimits.MaxMemory
	}
	return l
}

// Certificate says whether a hostname is served over TLS.
//
// Two values, because this build issues per host and has no notion of a
// certificate covering names other than the one it was requested for. An
// earlier version had a third, for names served from a wildcard the ingress
// controller already held, and it is worth recording why that is gone: a
// wildcard covers the names it was issued for and nothing else, so routing a
// name outside it still completed the request under the wrong certificate,
// which a browser reports as the site being impersonated. That is worse than
// no TLS, because no TLS at least fails honestly.
type Certificate string

const (
	// CertNone serves the hostname over plain HTTP. No TLS block is written
	// for it at all.
	CertNone Certificate = ""

	// CertIssued gets a certificate for this hostname specifically, from the
	// ACME resolver named by AppSpec.Issuer.
	//
	// Every routed hostname takes this when the install has a resolver
	// configured — a platform subdomain exactly as much as a domain somebody
	// brought. There is no shared certificate to fall back to and no case where
	// one name is served under another's certificate.
	CertIssued Certificate = "issued"
)

// HostSpec is one hostname routed to a workload, and how it is served.
//
// A pair rather than a hostname list beside a certificate list. The two are
// only meaningful together — a name whose certificate is decided somewhere
// else is a name that gets served under whatever certificate happened to be
// nearest, which is the bug this type exists to make unrepresentable.
type HostSpec struct {
	Name string
	Cert Certificate
}

// Host is a hostname served over plain HTTP.
func Host(name string) HostSpec { return HostSpec{Name: name, Cert: CertNone} }

// HostNames returns just the names, for the callers that route rather than
// terminate — HTTP log filters, Ingress rules.
func HostNames(hosts []HostSpec) []string {
	names := make([]string, 0, len(hosts))
	for _, h := range hosts {
		names = append(names, h.Name)
	}
	return names
}

// IssuerRef names the ACME resolver the ingress controller obtains
// certificates from — a Traefik certificatesResolvers entry, such as
// "letsencrypt".
//
// A struct around one string rather than a bare string, so that "no resolver
// configured" is asked for by name at every call site instead of being spelled
// as a comparison against "" that a reader has to interpret.
//
// The resolver is configured on the controller, not here. Nothing in this
// package can check that a resolver by this name exists: naming one that does
// not produces an Ingress that is accepted, never issued against, and served
// under the controller's own default certificate. That failure is silent by
// construction, which is why the name is install-level configuration rather
// than anything a tenant can set.
type IssuerRef struct {
	Name string
}

// Set reports whether a resolver is configured.
func (i IssuerRef) Set() bool { return i.Name != "" }

// AppSpec is the desired state of a long-running workload.
//
// Note what is absent: there is no field for privileged execution, host
// networking, host paths, or a service account token. Those are not omissions
// to be filled in later — the engine does not offer them, and the Kubernetes
// implementation hard-codes a restricted security context regardless of what a
// caller asks for.
type AppSpec struct {
	Ref

	Image    string
	Replicas int32

	// Command replaces the image's entrypoint and its arguments together.
	//
	// One field rather than the entrypoint/cmd pair a container image carries,
	// because that split only means something to whoever wrote the Dockerfile.
	// Once a caller is replacing the command line at all it is replacing the
	// whole of it, and Kubernetes agrees: a container that sets command and
	// leaves args empty drops the image's CMD rather than appending it.
	//
	// This is what lets one image run as several workloads — a web process and
	// the queue consumer that shares its code, deployed separately and scaled
	// separately. Empty runs whatever the image already says to.
	//
	// Already argv: no shell runs between this and the process, so the caller
	// has done the splitting and nothing here expands a variable or a glob.
	Command []string

	// Port the container listens on. Zero means the workload takes no traffic.
	Port int32

	Env map[string]string

	// Resource requests and limits, as Kubernetes quantity strings. Empty
	// fields fall back to the namespace LimitRange.
	CPURequest    string
	CPULimit      string
	MemoryRequest string
	MemoryLimit   string

	// WritableRootFilesystem disables the read-only root filesystem.
	//
	// The default (false) is correct and should stay the default: it is one of
	// the cheapest real defences available. But some images genuinely cannot
	// run without writing outside /tmp, and the honest choice is an explicit,
	// visible escape hatch rather than silently weakening the default for
	// everyone. /tmp is always writable — see the k8s implementation.
	WritableRootFilesystem bool

	// Hosts are the hostnames routed to this workload. Empty means the
	// workload is reachable only inside the cluster.
	//
	// Each carries where its certificate comes from, not who owns the name.
	// Whether a hostname is platform-issued or customer-claimed is still a
	// decision above this seam; what reaches the seam is the consequence —
	// this name is covered by a certificate the runtime already holds, or it
	// needs one of its own. See Certificate.
	Hosts []HostSpec

	// Internal keeps the workload off the public internet: no hostname, and a
	// Service on the port it actually listens on rather than the fixed one.
	Internal bool

	// RunAsUser is the uid the container runs as. Zero leaves it to the image.
	//
	// Needed because the security posture requires a non-root user and most
	// stock images do not name one — the kubelet then refuses the pod with
	// "image will run as root" rather than picking something. A source that
	// knows its image knows the uid; an arbitrary image does not, and gets
	// nothing here.
	RunAsUser int64

	// FSGroup owns the mounted volumes.
	//
	// A freshly provisioned claim belongs to root, so a container running as
	// anyone else cannot write to it. This is what makes a volume usable by a
	// non-root process, and without it storage and the security posture are
	// mutually exclusive.
	FSGroup int64

	// ScratchPaths are writable empty directories inside the container.
	//
	// The root filesystem is read-only, which most software is fine with until
	// it wants one specific path — a socket directory, a lock file. Naming
	// those is what lets the read-only default stay the default.
	ScratchPaths []string

	// HealthPath is an HTTP path on the workload's own port that reports
	// whether it is ready to serve. Empty means no probe.
	//
	// One path drives both probes, because an app that answers differently on
	// two paths is answering a question nobody asked it.
	HealthPath string

	// Liveness turns the same path into a restart condition as well.
	//
	// Off by default, and deliberately a separate switch. Readiness only
	// withholds traffic; liveness kills the container. A probe that is a little
	// too impatient turns a slow-starting app into a restart loop, which
	// presents as the app being broken rather than as the probe being wrong.
	Liveness bool

	// Secrets are environment values that must not appear in the pod template.
	//
	// They become a Kubernetes Secret the container reads with envFrom, rather
	// than literals in the Deployment — so they are absent from
	// `kubectl get deploy -o yaml`, which is the copy people read, paste into
	// issues, and check into repositories.
	Secrets map[string]string

	// Volumes are storage the workload keeps across redeploys.
	//
	// Attaching any forces the workload to recreate rather than roll on
	// deploy, and limits it to one replica — both because a ReadWriteOnce
	// claim mounts on one node at a time. See VolumeSpec.
	Volumes []VolumeSpec

	// Issuer names the ACME resolver that CertIssued hosts are issued from.
	// Empty means the install has none configured, and a host asking for a
	// certificate cannot be served one — see Validate.
	Issuer IssuerRef

	// CNAMETarget, when set, becomes the ExternalDNS target annotation, so that
	// controller publishes a CNAME rather than the nodes' own addresses as A
	// records. Empty leaves the annotation off: an install running no
	// ExternalDNS should not carry configuration for one.
	CNAMETarget string

	// HTTPSOnly routes through the ingress controller's secure entrypoint only.
	HTTPSOnly bool

	// RegistryAuth is a Docker config.json for pulling this app's image, when
	// it comes from a private registry. Empty leaves the namespace without a
	// pull secret, which is right for a public image.
	RegistryAuth []byte
}

// VolumeSpec is one piece of storage attached to a workload.
//
// Size is bytes rather than a Kubernetes quantity string so that comparing a
// new size against the old is arithmetic. That comparison is the whole of the
// expansion rule: Kubernetes cannot shrink a claim, and neither can anything
// else — the filesystem on it may be full.
type VolumeSpec struct {
	Name      string
	MountPath string
	SizeBytes int64

	// Class is the StorageClass. Empty means the cluster default.
	Class string
}

// Validate checks the spec well enough to avoid sending nonsense to a cluster.
func (s AppSpec) Validate() error {
	if err := s.Ref.Validate(); err != nil {
		return err
	}
	if s.Image == "" {
		return errors.New("app spec: image is required")
	}
	if s.Replicas < 0 {
		return fmt.Errorf("app spec: replicas must be >= 0, got %d", s.Replicas)
	}
	if s.Port < 0 || s.Port > 65535 {
		return fmt.Errorf("app spec: port must be within 0-65535, got %d", s.Port)
	}
	// Kubernetes accepts an empty first element and the kubelet then fails the
	// container with a message about an executable named "", which reads as a
	// platform fault rather than as the argument nobody filled in.
	if len(s.Command) > 0 && s.Command[0] == "" {
		return errors.New("app spec: command must not start with an empty argument")
	}
	if len(s.Hosts) > 0 && s.Port == 0 {
		return errors.New("app spec: hosts require a port to route to")
	}
	if err := s.validateHosts(); err != nil {
		return err
	}
	if err := s.validateVolumes(); err != nil {
		return err
	}
	if err := s.validateHealth(); err != nil {
		return err
	}
	if err := s.validateResources(); err != nil {
		return err
	}
	return nil
}

// validateResources checks CPU and memory as syntax only.
//
// Not against the namespace's actual ceiling: this spec carries no namespace,
// and Limits lives on NamespaceSpec, resolved separately at apply time. A
// caller that wants "does this fit" — which the CLI and the eventual web form
// both do, so a bad request fails with a clear message before it reaches the
// cluster — calls FitsWithinLimits itself, with the ceiling in hand.
func (s AppSpec) validateResources() error {
	for _, f := range []struct {
		label string
		value string
		parse func(string) (int64, error)
	}{
		{"cpu request", s.CPURequest, ParseCPUQuantity},
		{"cpu limit", s.CPULimit, ParseCPUQuantity},
		{"memory request", s.MemoryRequest, ParseMemoryQuantity},
		{"memory limit", s.MemoryLimit, ParseMemoryQuantity},
	} {
		if f.value == "" {
			continue
		}
		if _, err := f.parse(f.value); err != nil {
			return fmt.Errorf("app spec: %s: %w", f.label, err)
		}
	}
	if s.CPURequest != "" && s.CPULimit != "" {
		req, _ := ParseCPUQuantity(s.CPURequest)
		lim, _ := ParseCPUQuantity(s.CPULimit)
		if req > lim {
			return fmt.Errorf("app spec: cpu request %q is more than cpu limit %q",
				s.CPURequest, s.CPULimit)
		}
	}
	if s.MemoryRequest != "" && s.MemoryLimit != "" {
		req, _ := ParseMemoryQuantity(s.MemoryRequest)
		lim, _ := ParseMemoryQuantity(s.MemoryLimit)
		if req > lim {
			return fmt.Errorf("app spec: memory request %q is more than memory limit %q",
				s.MemoryRequest, s.MemoryLimit)
		}
	}
	return nil
}

// FitsWithinLimits reports whether this spec's resources are inside a
// namespace's ceiling. Empty fields always fit — they fall back to the
// namespace default rather than requesting anything.
//
// Split from Validate because Validate has no namespace to check against; a
// caller that does — the app service, sizing a request before it writes one —
// calls this once it has resolved which ceiling applies.
func (s AppSpec) FitsWithinLimits(limits ResourceLimits) error {
	limits = limits.OrDefaults()
	maxCPU, err := ParseCPUQuantity(limits.MaxCPU)
	if err != nil {
		return fmt.Errorf("app spec: namespace max cpu %q: %w", limits.MaxCPU, err)
	}
	maxMemory, err := ParseMemoryQuantity(limits.MaxMemory)
	if err != nil {
		return fmt.Errorf("app spec: namespace max memory %q: %w", limits.MaxMemory, err)
	}

	for _, f := range []struct {
		label string
		value string
		max   int64
		parse func(string) (int64, error)
		unit  string
	}{
		{"cpu request", s.CPURequest, maxCPU, ParseCPUQuantity, limits.MaxCPU},
		{"cpu limit", s.CPULimit, maxCPU, ParseCPUQuantity, limits.MaxCPU},
		{"memory request", s.MemoryRequest, maxMemory, ParseMemoryQuantity, limits.MaxMemory},
		{"memory limit", s.MemoryLimit, maxMemory, ParseMemoryQuantity, limits.MaxMemory},
	} {
		if f.value == "" {
			continue
		}
		got, err := f.parse(f.value)
		if err != nil {
			return fmt.Errorf("app spec: %s: %w", f.label, err)
		}
		if got > f.max {
			return fmt.Errorf("app spec: %s %q is more than this install's ceiling of %s",
				f.label, f.value, f.unit)
		}
	}
	return nil
}

// EffectiveLimits returns the limits a container must carry for its requests
// to be admitted, given the namespace's defaults.
//
// A request with no limit is not left without one: the namespace LimitRange
// fills in its default limit, and when the request is larger than that default
// the pod is refused at admission — request above limit — while the Deployment
// that asked for it applies cleanly. The deploy goes green and no new pod ever
// starts. Asking for more memory than the default is the whole reason the
// request fields exist, so that case gets a limit equal to the request rather
// than a default that contradicts it.
//
// An explicit limit is returned untouched, and so is an unset one whose request
// fits under the default: the LimitRange's answer is the right one there.
func (s AppSpec) EffectiveLimits(limits ResourceLimits) (cpu, memory string) {
	limits = limits.OrDefaults()
	return effectiveLimit(s.CPURequest, s.CPULimit, limits.DefaultCPU, ParseCPUQuantity),
		effectiveLimit(s.MemoryRequest, s.MemoryLimit, limits.DefaultMemory, ParseMemoryQuantity)
}

func effectiveLimit(
	request, limit, fallback string, parse func(string) (int64, error),
) string {
	if limit != "" || request == "" {
		return limit
	}
	req, err := parse(request)
	if err != nil {
		return limit
	}
	def, err := parse(fallback)
	if err != nil || req <= def {
		return limit
	}
	return request
}

// Phase is a coarse lifecycle state, deliberately smaller than the set of
// conditions Kubernetes reports.
type Phase string

const (
	PhasePending  Phase = "pending"
	PhaseRunning  Phase = "running"
	PhaseDegraded Phase = "degraded"
	PhaseStopped  Phase = "stopped"
)

// AppStatus is the observed state of a workload.
type AppStatus struct {
	Phase     Phase
	Desired   int32
	Ready     int32
	Available int32
	Message   string

	// Updated is how many replicas are running the CURRENT template, and Total
	// is how many exist at all. During a rolling update Total exceeds Desired
	// and the difference is the previous version, still serving.
	Updated int32
	Total   int32

	// RolloutComplete answers the question Ready alone cannot: is the version
	// just deployed the only one taking traffic?
	//
	// Ready >= Desired is true throughout a rolling update, because the OLD
	// replica satisfies it by itself — so a deploy watched on that signal
	// reports success while the previous image is still answering. That is not
	// hypothetical: it is how a deploy of this repository went green while the
	// endpoint it had just changed still served the old behaviour.
	//
	// Derived here rather than left to callers to assemble from four fields,
	// because every caller would have to get the same subtle rule right and
	// the interesting case only appears in the seconds a rollout is in flight.
	RolloutComplete bool
}

// Orchestrator applies desired state to a runtime and reports back what it
// observes.
//
// Implementations must be safe to call repeatedly with the same arguments:
// every method is expected to converge rather than fail on "already exists".
type Orchestrator interface {
	// EnsureNamespace creates or updates an owner's namespace, including the
	// security posture and default limits that go with it.
	EnsureNamespace(ctx context.Context, spec NamespaceSpec) error

	// DeleteNamespace removes a namespace and everything in it. It returns nil
	// if the namespace is already gone.
	DeleteNamespace(ctx context.Context, name string) error

	// ApplyApp converges a workload to the given spec.
	ApplyApp(ctx context.Context, spec AppSpec) error

	// DeleteApp removes a workload. It returns nil if already gone.
	DeleteApp(ctx context.Context, ref Ref) error

	// AppStatus reports observed state. It returns ErrNotFound if the workload
	// does not exist.
	AppStatus(ctx context.Context, ref Ref) (AppStatus, error)

	// Ping verifies the runtime is reachable. Used by health checks and at
	// startup, so a misconfigured cluster fails loudly instead of at first
	// deploy.
	Ping(ctx context.Context) error

	ClusterInspector
}

// VolumeRemover deletes the storage behind a volume.
//
// Optional and asserted for, like Runner. It is separate from ApplyApp on
// purpose: applying a spec never destroys storage, however the spec changed,
// because an edit must not be able to cost somebody their data. This is the
// other half — the explicit, named, confirmed delete — and it is the only
// thing that removes a claim short of deleting the whole app.
type VolumeRemover interface {
	// RemoveVolume deletes the claim for one of an app's volumes. Removing one
	// that is already gone is not an error.
	RemoveVolume(ctx context.Context, ref Ref, volume string) error
}

// NodeManager takes a machine out of service.
//
// Optional, and asserted for rather than required. Everything else here can be
// served by a restricted credential — inspection from a cache or a read
// replica, workloads through a namespaced role — and evicting pods across every
// namespace and deleting a node object is the one thing that cannot. An
// implementation that cannot do it simply does not satisfy this, and the
// surface offering it stays off rather than failing when somebody presses it.
//
// Deliberately not part of ClusterInspector, which is read-only by design.
type NodeManager interface {
	// Cordon stops or resumes scheduling onto a node. It does not move
	// anything already running there.
	Cordon(ctx context.Context, node string, unschedulable bool) error

	// Drain evicts the pods a node is running and reports how many it asked
	// to leave.
	//
	// Eviction is a request, not a deletion: it respects disruption budgets,
	// so a pod whose budget would be violated stays and is reported rather
	// than being taken down anyway. It returns once the evictions are
	// requested, not once they have finished — the caller watches the node
	// empty rather than holding a request open for however long that takes.
	Drain(ctx context.Context, node string) (requested int, err error)

	// DeleteNode removes the node object. The machine itself is not touched:
	// it stops being part of the cluster, and shutting it down is a separate
	// act somebody performs where the machine is.
	DeleteNode(ctx context.Context, node string) error
}

// ClusterInspector reports on the runtime itself rather than on workloads.
//
// Read-only by design. Everything that mutates a cluster goes through the
// workload methods above, so an implementation can serve inspection from a
// cache, a read replica, or a restricted credential without that choice
// leaking into the deploy path.
type ClusterInspector interface {
	// ClusterSummary returns headline capacity and utilisation.
	ClusterSummary(ctx context.Context) (ClusterSummary, error)

	// Nodes lists the machines backing the runtime.
	Nodes(ctx context.Context) ([]NodeInfo, error)

	// Pods lists running pods.
	Pods(ctx context.Context, opts PodListOptions) ([]PodInfo, error)

	// Events lists recent events, newest first, capped at limit.
	//
	// Scoped to the namespaces owner owns. An empty owner is the whole
	// cluster, which only a caller entitled to see every team should ask for:
	// an event names pods, images and the reasons they failed, and another
	// team's are not this caller's to read.
	Events(ctx context.Context, owner OwnerID, limit int) ([]EventInfo, error)

	// Logs reads a container's output.
	//
	// On the read-only seam because it is a read. The scoping that matters is
	// not here: the namespace and pod arrive already resolved from an app the
	// caller looked up by owner, because a pod name on its own is enough to
	// read another tenant's logs.
	Logs(ctx context.Context, opts LogOptions) ([]LogLine, error)

	// LogStream follows a container's output until ctx is done.
	//
	// Separate from Logs rather than a flag on LogOptions: the batch call
	// returns a complete slice, and a flag that makes it never return would
	// leave that signature honest for one value of one field and false for the
	// other.
	//
	// The iterator holds a connection open for as long as it is read, so a
	// caller must either drain it or cancel ctx. Scoping is the caller's job
	// here exactly as it is for Logs — the namespace and pod arrive already
	// resolved from an app looked up by owner.
	LogStream(ctx context.Context, opts LogOptions) (iter.Seq2[LogLine, error], error)

	// Volumes lists an owner's persistent volume claims.
	//
	// Scoped rather than cluster-wide: a claim names the workload it belongs to,
	// and one team reading another's is a disclosure. A claim the engine did not
	// create carries no owner and belongs to whoever runs the cluster, so it is
	// shown to nobody here.
	Volumes(ctx context.Context, owner OwnerID) ([]VolumeInfo, error)
}

// validateHosts checks the hostnames and that each one can actually be served
// the way it asks to be.
//
// The issuer check is the substantive one. A host asking for its own
// certificate on an install with no issuer configured is refused rather than
// quietly downgraded to the controller's default, because the downgrade is
// invisible: the deploy succeeds, the Ingress routes, and the failure surfaces
// as a certificate warning to whoever brought the domain. Refusing here puts
// it in front of the person who can fix it.
func (s AppSpec) validateHosts() error {
	seen := make(map[string]bool, len(s.Hosts))
	for _, h := range s.Hosts {
		if !hostRE.MatchString(h.Name) {
			return fmt.Errorf("app spec: %q is not a valid hostname", h.Name)
		}
		if seen[h.Name] {
			return fmt.Errorf("app spec: %q is routed twice", h.Name)
		}
		seen[h.Name] = true

		switch h.Cert {
		case CertNone:
		case CertIssued:
			if !s.Issuer.Set() {
				return fmt.Errorf(
					"app spec: %q needs a certificate and no ACME resolver is configured", h.Name)
			}
		default:
			return fmt.Errorf("app spec: %q has unknown certificate source %q", h.Name, h.Cert)
		}
	}
	return nil
}

// IssuedHosts returns the hostnames the resolver obtains a certificate for.
func (s AppSpec) IssuedHosts() []string { return s.hostsWithCert(CertIssued) }

func (s AppSpec) hostsWithCert(c Certificate) []string {
	var out []string
	for _, h := range s.Hosts {
		if h.Cert == c {
			out = append(out, h.Name)
		}
	}
	return out
}

// validateVolumes checks the storage attached to a workload.
func (s AppSpec) validateVolumes() error {
	if len(s.Volumes) == 0 {
		return nil
	}

	// A ReadWriteOnce claim mounts on one node at a time, so a second pod has
	// nowhere to schedule that can also reach the volume. Refused here rather
	// than left to the cluster, where it appears as a pod that stays Pending
	// with the reason somewhere nobody is looking.
	if s.Replicas > 1 {
		return fmt.Errorf(
			"app spec: a workload with storage runs one replica, not %d — "+
				"its volume can only be mounted by one pod at a time", s.Replicas)
	}

	seen := make(map[string]bool, len(s.Volumes))
	for _, v := range s.Volumes {
		switch {
		case !dnsLabel.MatchString(v.Name):
			return fmt.Errorf("app spec: %q is not a valid volume name", v.Name)
		case v.SizeBytes <= 0:
			return fmt.Errorf("app spec: volume %q needs a size", v.Name)
		case !path.IsAbs(v.MountPath):
			return fmt.Errorf("app spec: volume %q mount path must be absolute", v.Name)
		case v.MountPath == "/":
			return fmt.Errorf("app spec: volume %q cannot be mounted at /", v.Name)
		// path.Clean removes a trailing slash and resolves "..", so a path that
		// is not already clean is one where what was asked for and what would
		// be mounted differ.
		case path.Clean(v.MountPath) != v.MountPath:
			return fmt.Errorf("app spec: volume %q mount path %q is not a clean path",
				v.Name, v.MountPath)
		case seen[v.MountPath]:
			return fmt.Errorf("app spec: two volumes are mounted at %q", v.MountPath)
		}
		seen[v.MountPath] = true
	}
	return nil
}

// validateHealth checks the probe settings.
func (s AppSpec) validateHealth() error {
	if s.Liveness && s.HealthPath == "" {
		return errors.New(
			"app spec: liveness needs a health path — restarting a container on a " +
				"condition nobody specified would restart a working one")
	}
	if s.HealthPath == "" {
		return nil
	}
	if s.Port == 0 {
		return errors.New("app spec: a health path needs a port to probe")
	}
	// Kubernetes takes a path, not a URL: anything with a scheme, a query or a
	// space is a caller who has confused the two, and the pod would be rejected
	// with a message about the field rather than about what they typed.
	switch {
	case !path.IsAbs(s.HealthPath):
		return fmt.Errorf("app spec: health path %q must be absolute", s.HealthPath)
	case strings.ContainsAny(s.HealthPath, " ?#"):
		return fmt.Errorf("app spec: health path %q must be a path, not a URL", s.HealthPath)
	case path.Clean(s.HealthPath) != s.HealthPath:
		return fmt.Errorf("app spec: health path %q is not a clean path", s.HealthPath)
	}
	return nil
}

// ErrNotStarted means a container exists but has not run yet.
//
// Its own error because it is not a failure to read: there is genuinely no log
// , and the reason is on the pod rather than in the log. Reported as a failure
// it reads as "the log is broken" for a container whose problem is that it
// never started — which is the more useful thing to say and is already on
// screen a few lines above.
var ErrNotStarted = errors.New("orchestrator: the container has not started")

// PullSecretName is the Secret an app's namespace holds its pull credential
// in. Named here rather than in the Kubernetes layer because the app service
// decides when to supply one.
const PullSecretName = "ozymandis-registry"

// BuildRequest is one build of a repository into an image.
type BuildRequest struct {
	// Owner scopes the build's own resources, so a Job can be found and
	// cleaned up by the team it belongs to.
	Owner OwnerID

	// App is the app being built, for naming and labelling only.
	App string

	// Image is where the result must be pushed, fully qualified. Decided by
	// the caller rather than here: the path encodes which team owns the image,
	// and a builder choosing it could put one team's build in another's path.
	Image string

	// RepoURL, Ref and Subdir are what to build.
	RepoURL string
	Ref     string
	Subdir  string

	// Insecure means the registry speaks plain HTTP, so the push has to be
	// told not to expect TLS. Both build strategies need it and neither
	// discovers it, so it travels with the request.
	Insecure bool

	// RegistryAuth is a Docker config.json authorising the push. Passed per
	// build rather than held by the orchestrator, so the credential lives in
	// the one package allowed to unseal it and crosses this seam only when a
	// build actually needs it.
	RegistryAuth []byte

	// SSHKey is an OpenSSH private key for cloning a private repository, or
	// nil for a public one.
	//
	// Passed per build for the same reason RegistryAuth is: it is unsealed in
	// the one package allowed to, and crosses this seam only when a clone
	// actually needs it. An implementation must put it somewhere the clone can
	// read and nowhere the built image can — a key baked into a layer is a key
	// published with the image.
	SSHKey []byte

	// Log receives output as it arrives. A build that only reported at the end
	// would be silent for the several minutes it is most worth watching.
	Log func(chunk string)
}

// BuildResult is what a build produced.
type BuildResult struct {
	// CommitSHA is what was actually built. A branch moves; this is the answer
	// to "what is running" a week later.
	CommitSHA string

	// RunAsUser is the numeric uid the image runs as, resolved during the
	// build. Zero when it could not be worked out, which leaves the decision
	// where it was before.
	RunAsUser int64
}

// Builder turns a repository into an image.
//
// Optional, like NodeManager, and for the same reason: an orchestrator that
// cannot run a build is a working orchestrator, and folding this into the
// required interface would make every implementation carry it.
type Builder interface {
	Build(ctx context.Context, req BuildRequest) (BuildResult, error)

	// BuildJobName is the name the Job for a request will have, known before
	// the build starts so it can be recorded. Deriving it here rather than
	// passing one in keeps the naming in the layer that has to make it a legal
	// Kubernetes object name.
	BuildJobName(req BuildRequest) string

	// BuildState reports what the cluster says about a build that was started
	// earlier, by name.
	//
	// This is what makes an interrupted build recoverable: the goroutine that
	// started it does not survive a restart and never existed on the other
	// replicas, but the Job is there for all of them to read.
	BuildState(ctx context.Context, jobName string) (BuildState, error)
}

// RemoteReader reports the commit at the head of each repository.
//
// Optional, like Builder: an orchestrator without it is a working one whose
// installs need webhooks.
type RemoteReader interface {
	// RemoteHeads answers for as many repositories as it is asked about in one
	// pass, keyed by RemoteRequest.Key. One that cannot be read is an entry with
	// an Err; the error returned is for a pass that did not happen at all.
	RemoteHeads(ctx context.Context, reqs []RemoteRequest) (map[string]RemoteHead, error)
}

// RemoteRequest names one branch of one repository.
type RemoteRequest struct {
	Key     string // the caller's id for the entry
	RepoURL string
	Ref     string
	SSHKey  []byte // empty for a public repository
}

// RemoteHead is what was found there.
type RemoteHead struct {
	SHA string
	Err string // why it could not be read; empty on success
}

// BuildState is what the cluster knows about a build.
type BuildState struct {
	// Found is false when there is no such Job. That means it finished and was
	// cleaned up, or it never started — either way nothing is running, which
	// is the answer the reconciler needs.
	Found bool

	// Done and Failed describe a Job that is still there.
	Done   bool
	Failed bool
	Reason string

	// FinishedAt is when a Done Job reached that state, zero when unknown. The
	// reconciler waits on it: a Job that completed a moment ago still has a
	// goroutine about to record the result.
	FinishedAt time.Time
}

// Why an app's HTTP log is empty.
const (
	// HTTPLogNotEnabled means the ingress controller is running and is not
	// writing an access log. A setting, not a fault, and a different thing to
	// tell somebody than "no requests yet".
	HTTPLogNotEnabled = "not-enabled"

	// HTTPLogNoController means no ingress controller was found at all.
	HTTPLogNoController = "no-controller"
)

// HTTPLogOptions asks for the requests made to some hostnames.
type HTTPLogOptions struct {
	// Hosts is the tenancy boundary. One controller logs every tenant's
	// traffic, so the caller resolves which hosts belong to the app from an
	// owner-scoped query and this layer never decides it.
	Hosts []string
}

// HTTPLogs is what the ingress controller recorded.
type HTTPLogs struct {
	Lines []HTTPLogLine

	// Reason explains an empty result that is not simply "no traffic".
	Reason string
}

// HTTPLogLine is one request as the ingress controller saw it.
type HTTPLogLine struct {
	At       time.Time
	Host     string
	Method   string
	Path     string
	Protocol string
	Status   int
	Bytes    int64
	Client   string
	Duration time.Duration
}

// HTTPLogger is an orchestrator that can report requests.
//
// Optional, like Builder and NodeManager: an orchestrator with no ingress
// controller in front of it is still a working orchestrator.
// ErrNotSupported means this cluster cannot be asked to do something.
//
// A configuration answer rather than a failure: an ingress controller somebody
// else installed is not broken, it is simply not Ozymandis's to reconfigure.
var ErrNotSupported = errors.New("orchestrator: not supported on this cluster")

type HTTPLogger interface {
	HTTPLogs(ctx context.Context, opts HTTPLogOptions) (HTTPLogs, error)

	// HTTPLogHint is the configuration that switches the access log on, for
	// the page to show when Ozymandis cannot apply it.
	HTTPLogHint() string

	// EnableHTTPLogs applies it, where this cluster's controller is one Ozymandis
	// can reconfigure. An action somebody takes rather than something done on
	// their behalf: it restarts a controller every workload routes through.
	EnableHTTPLogs(ctx context.Context) error

	// HTTPLogsEnabled reports whether the running controller is writing one.
	HTTPLogsEnabled(ctx context.Context) bool
}
