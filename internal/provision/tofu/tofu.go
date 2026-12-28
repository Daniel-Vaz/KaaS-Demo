// Package tofu is the real provision.Provisioner for KVM: it drives OpenTofu against
// the libvirt module in infra/libvirt/, one workspace per cluster.
//
// The OpenTofu mechanics (workspace, module copy, tfvars, init/apply/destroy, output parsing,
// GC listing) live in internal/provision/tofurunner, shared with the vSphere backend; what stays
// here is libvirt-specific: the module's variables, golden-image resolution under ImageDir, and
// pre-staging images into a remote hypervisor's pool.
//
// Postgres remains the single source of truth; the per-cluster OpenTofu state
// under WorkDir is a derived artifact. If it's lost, the reconciler re-creates the
// workspace and `apply` re-converges. Every method is idempotent (`apply`/`destroy`).
package tofu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/Daniel-Vaz/KaaS-demo/internal/events"
	"github.com/Daniel-Vaz/KaaS-demo/internal/procstream"
	"github.com/Daniel-Vaz/KaaS-demo/internal/provision"
	"github.com/Daniel-Vaz/KaaS-demo/internal/provision/tofurunner"
)

// ImageStager makes a golden image available as a volume in the hypervisor's storage pool and
// reports the path it lives at there, so the module can back node volumes onto it directly instead
// of importing it through OpenTofu. Satisfied by *kvmhost.Host; nil for a local hypervisor, where
// the provider imports images itself.
type ImageStager interface {
	StageImage(ctx context.Context, pool, name, localPath string, emit func(string)) (string, error)
}

type Config struct {
	Bin        string // "tofu"
	ModuleDir  string // abs path to infra/libvirt (copied into each workspace)
	WorkDir    string // base dir for per-cluster workspaces
	LibvirtURI string // "qemu:///system"
	Pool       string // libvirt storage pool, e.g. "default"
	BaseImage  string // fallback base/golden qcow2 (used when a node's image isn't in ImageDir)
	ImageDir   string // optional dir of per-(OS,k8s) golden images (see catalog.GoldenImageName)
	// Stager, when set (a remote KVM host), uploads each golden image into the hypervisor's pool ONCE
	// and has the module back node volumes onto it there - instead of the provider streaming it over
	// the libvirt connection once per cluster. See kvmhost.StageImage.
	Stager       ImageStager
	SSHPublicKey string       // injected via cloud-init
	Events       events.Sink  // optional; streams tofu output as events
	Log          *slog.Logger // required
}

type Provisioner struct {
	cfg Config
	run *tofurunner.Runner
}

// New validates config and returns a Provisioner. It does not touch libvirt.
func New(cfg Config) (*Provisioner, error) {
	if cfg.Bin == "" {
		cfg.Bin = "tofu"
	}
	if cfg.LibvirtURI == "" {
		cfg.LibvirtURI = "qemu:///system"
	}
	if cfg.Pool == "" {
		cfg.Pool = "default"
	}
	for name, v := range map[string]string{"ModuleDir": cfg.ModuleDir, "WorkDir": cfg.WorkDir, "BaseImage": cfg.BaseImage, "SSHPublicKey": cfg.SSHPublicKey} {
		if v == "" {
			return nil, fmt.Errorf("tofu: %s is required", name)
		}
	}
	if cfg.Log == nil {
		return nil, fmt.Errorf("tofu: Log is required")
	}
	return &Provisioner{cfg: cfg, run: &tofurunner.Runner{
		Bin:       cfg.Bin,
		ModuleDir: cfg.ModuleDir,
		WorkDir:   cfg.WorkDir,
		Machines:  []string{"libvirt_domain.node", "libvirt_volume.node"},
		DataDisks: []string{"libvirt_volume.extra"},
		Events:    cfg.Events,
		Log:       cfg.Log,
	}}, nil
}

// tfvars mirrors infra/libvirt/variables.tf.
type tfvars struct {
	ClusterName string `json:"cluster_name"`
	LibvirtURI  string `json:"libvirt_uri"`
	Pool        string `json:"pool"`
	NetworkCIDR string `json:"network_cidr"`
	NetworkMode string `json:"network_mode"`
	// BaseImage and Nodes[].Image are PATHS (where OpenTofu runs) normally, and VOLUME NAMES already
	// in Pool when PreloadedImages is set - see the module's `preloaded_images`.
	BaseImage        string    `json:"base_image"`
	PreloadedImages  bool      `json:"preloaded_images"`
	SSHAuthorizedKey string    `json:"ssh_authorized_key"`
	Nodes            []tfvNode `json:"nodes"`
}

type tfvNode struct {
	Name       string    `json:"name"`
	Role       string    `json:"role"`
	CPUs       int       `json:"cpus"`
	MemMB      int       `json:"mem_mb"`
	DiskGB     int       `json:"disk_gb"`
	Image      string    `json:"image"` // per-node golden image path; "" falls back to base_image in the module
	ExtraDisks []tfvDisk `json:"extra_disks"`
}

type tfvDisk struct {
	Name   string `json:"name"`
	SizeGB int    `json:"size_gb"`
	WWN    string `json:"wwn"`
}

func (p *Provisioner) EnsureNodes(ctx context.Context, clusterID string, netSpec provision.NetworkSpec, specs []provision.NodeSpec) ([]provision.ProvisionedNode, error) {
	return p.converge(ctx, clusterID, netSpec, specs, "")
}

// converge applies the module for specs. broken names a node to rebuild even though nothing about it
// changed (ReplaceNode); it is "" for an ordinary converge.
func (p *Provisioner) converge(ctx context.Context, clusterID string, netSpec provision.NetworkSpec, specs []provision.NodeSpec, broken string) ([]provision.ProvisionedNode, error) {
	ws, err := p.run.EnsureWorkspace(clusterID)
	if err != nil {
		return nil, fmt.Errorf("tofu: %w", err)
	}
	st, err := p.run.State(ws)
	if err != nil {
		return nil, fmt.Errorf("tofu: %w", err)
	}
	if err := p.removeLeftovers(ctx, clusterID, st); err != nil {
		return nil, fmt.Errorf("tofu: %w", err)
	}
	images, err := p.images(clusterID, specs, st)
	if err != nil {
		return nil, fmt.Errorf("tofu: %w", err)
	}
	// With a remote hypervisor the images must already be in its pool before apply - the module backs
	// node volumes onto them by path and imports nothing. Idempotent, and the only slow part of a
	// first run. Locally this is a no-op and the map comes back empty.
	staged, err := p.stageImages(ctx, clusterID, images)
	if err != nil {
		return nil, err
	}
	if err := p.run.WriteVars(ws, p.vars(clusterID, netSpec, specs, images, staged)); err != nil {
		return nil, fmt.Errorf("tofu: write vars: %w", err)
	}
	// Extra-disk attachment is converged out of band (the module marks the domain's disk list
	// ignore_changes - see disks.go), and the order around apply is load-bearing: a disk's volume
	// must exist for exactly as long as the disk is attached. So DETACH removed disks first (while
	// their volumes still exist), let apply delete those volumes and create new ones, then ATTACH the
	// new ones. Detaching after apply would leave a domain pointing at a volume apply just deleted,
	// which wedges every later refresh including destroy.
	if err := p.detachRemovedDisks(ctx, clusterID, ws, specs); err != nil {
		return nil, fmt.Errorf("tofu: detach disks: %w", err)
	}
	var replace []string
	if broken != "" {
		// The same contract, and it bites harder here: apply is about to destroy this domain, and a domain
		// destroyed while an extra disk is attached leaves tofu holding a volume reference it can no longer
		// resolve. So detach first, rebuild, then re-attach.
		if err := p.detachDisksForNode(ctx, clusterID, broken); err != nil {
			return nil, fmt.Errorf("tofu: detach disks before rebuilding %s: %w", broken, err)
		}
		replace = rebuildAddrs(broken)
	}
	nodes, err := p.run.Apply(ctx, ws, clusterID, specs, replace...)
	if err != nil {
		return nil, err
	}
	if err := p.attachNewDisks(ctx, clusterID, ws, specs); err != nil {
		return nil, fmt.Errorf("tofu: attach disks: %w", err)
	}
	return nodes, nil
}

func (p *Provisioner) DestroyCluster(ctx context.Context, clusterID string) error {
	// `tofu destroy` removes only what it has a record of: anything else would be left behind for good,
	// down to a VM still running without its disks.
	st, err := p.run.State(p.run.Workspace(clusterID))
	if err != nil {
		return fmt.Errorf("tofu: %w", err)
	}
	if err := p.removeLeftovers(ctx, clusterID, st); err != nil {
		return fmt.Errorf("tofu: %w", err)
	}
	// Extra disks are attached out of band and their volumes are owned by tofu (see disks.go). Detach
	// every extra disk from every domain first, so tofu's destroy-time refresh never has to resolve a
	// volume a prior removal already deleted - a dangling disk reference makes the refresh fail and
	// wedges destroy permanently. Best-effort: a cleanly-torn-down cluster has nothing to detach.
	p.detachExtraDisksBeforeDestroy(ctx, clusterID)
	return p.run.DestroyAndRemove(ctx, clusterID)
}

// ListManaged returns the cluster IDs this provisioner has infrastructure for (see
// tofurunner.Runner.ListManaged).
func (p *Provisioner) ListManaged(ctx context.Context) ([]string, error) {
	return p.run.ListManaged(ctx)
}

// nodeImage is where one node's root disk is cloned from.
type nodeImage struct {
	path string // "" = the module's base_image fallback
	// cloned is set for a node in service: path is then what its disk already backs onto, exactly as the
	// module was given it when the node was created - on a remote hypervisor, a path in its pool.
	cloned bool
}

// images resolves the image of every node, by VM name.
//
// A node in service keeps what its root disk was really cloned from, read back from the OpenTofu state
// rather than resolved from the image's name again. The answer to that lookup changes under a running
// node: an image missing when the node was created, and baked since, now resolves; one deleted since
// falls back to the base image. The module sees a different path either way, and a different path is a
// different disk - it would rebuild the node over a file that has nothing to do with it.
func (p *Provisioner) images(clusterID string, specs []provision.NodeSpec, st tofurunner.State) (map[string]nodeImage, error) {
	cloned, err := clonedFrom(st)
	if err != nil {
		return nil, err
	}
	out := make(map[string]nodeImage, len(specs))
	for _, s := range specs {
		if path := cloned[s.VMName]; path != "" && s.InService {
			out[s.VMName] = nodeImage{path: path, cloned: true}
			continue
		}
		path := p.resolveImage(s.Image)
		// Make image resolution visible in the timeline: whether a node boots its per-version golden
		// image or falls back to the single base image is the difference between an OS upgrade that
		// works and one that silently keeps the old OS. A fallback where a specific image WAS wanted
		// is a warning - the node will not be on the OS the store records.
		switch {
		case s.Image != "" && path == "":
			p.run.Emit(clusterID, "warn", fmt.Sprintf("node %s: golden image %q not found under KAAS_IMAGE_DIR=%q - falling back to base image %s (OS will NOT change)", s.VMName, s.Image, p.cfg.ImageDir, p.cfg.BaseImage))
		case path != "":
			p.run.Emit(clusterID, "info", fmt.Sprintf("node %s: using golden image %s", s.VMName, path))
		}
		out[s.VMName] = nodeImage{path: path}
	}
	return out, nil
}

// volume is the part of a libvirt_volume's recorded attributes that matters here.
type volume struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	BackingStore struct {
		Path string `json:"path"`
	} `json:"backing_store"`
}

// volumes reads one of the module's libvirt_volume resources out of the OpenTofu state, by key.
func volumes(st tofurunner.State, resource string) (map[string]volume, error) {
	out := map[string]volume{}
	for key, raw := range st.Instances("libvirt_volume", resource) {
		var v volume
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("read libvirt_volume.%s[%q] from the tofu state: %w", resource, key, err)
		}
		out[key] = v
	}
	return out, nil
}

// clonedFrom reads which image each node's root disk was cloned from out of the OpenTofu state, in the
// form the module takes it. The disk itself names the volume it backs onto: an image the provider
// imported for this cluster (libvirt_volume.base, keyed by the path it was imported from), or - when
// the images are preloaded - the image itself.
func clonedFrom(st tofurunner.State) (map[string]string, error) {
	bases, err := volumes(st, "base")
	if err != nil {
		return nil, err
	}
	nodes, err := volumes(st, "node")
	if err != nil {
		return nil, err
	}
	imported := make(map[string]string, len(bases))
	for image, v := range bases {
		imported[v.Path] = image
	}
	out := make(map[string]string, len(nodes))
	for vm, v := range nodes {
		out[vm] = v.BackingStore.Path
		if image, ok := imported[v.BackingStore.Path]; ok {
			out[vm] = image
		}
	}
	return out, nil
}

// removeLeftovers removes what an interrupted apply created in libvirt without recording it.
//
// Two of the module's resources take minutes to create and are recorded only at the end: the golden
// image being imported into the pool, and a domain, which counts as created once the VM has reported
// its address. An apply cut short in between - a worker restarted, a VM too slow to boot - leaves the
// object in libvirt and OpenTofu unaware of it, and every later apply then fails on "already exists":
// the cluster could neither be finished nor fully deleted without someone at a virsh prompt.
//
// OpenTofu records resources in dependency order, which is what makes a leftover recognisable instead
// of guessed at: the cluster's network is in the state while the image is not, or a node's root disk is
// while its domain is not. A workspace that LOST its state has neither, and nothing is touched there -
// those objects are the running cluster. Removing a domain never touches its disks.
func (p *Provisioner) removeLeftovers(ctx context.Context, clusterID string, st tofurunner.State) error {
	virsh := func(args ...string) error {
		return procstream.Run(ctx, "", nil, p.run.EmitFor(clusterID), "virsh", append([]string{"-c", p.cfg.LibvirtURI}, args...)...)
	}
	var domains []string
	for vm := range st.Instances("libvirt_volume", "node") {
		if !st.Has("libvirt_domain", "node", vm) {
			domains = append(domains, vm)
		}
	}
	if len(domains) > 0 {
		power, err := p.NodePower(ctx, clusterID)
		if err != nil {
			return err
		}
		for _, vm := range domains {
			running, exists := power[vm]
			if !exists {
				continue
			}
			p.run.Emit(clusterID, "info", fmt.Sprintf("node %s: an earlier attempt was interrupted while this VM booted - removing it to create it properly", vm))
			if running {
				if err := virsh("destroy", clusterID+"-"+vm); err != nil {
					return fmt.Errorf("stop half-created VM %s: %w", vm, err)
				}
			}
			if err := virsh("undefine", clusterID+"-"+vm); err != nil {
				return fmt.Errorf("remove half-created VM %s: %w", vm, err)
			}
		}
	}

	if p.cfg.Stager != nil || !st.Has("libvirt_network", "cluster", "") {
		return nil // images are not imported per cluster here, or this is not the state of a live cluster
	}
	keep := map[string]bool{}
	for _, resource := range []string{"base", "node"} {
		vols, err := volumes(st, resource)
		if err != nil {
			return err
		}
		for _, v := range vols {
			keep[v.Name] = true
			keep[filepath.Base(v.BackingStore.Path)] = true
		}
	}
	out, err := procstream.Capture(ctx, "", nil, silent, "virsh", "-c", p.cfg.LibvirtURI, "vol-list", p.cfg.Pool)
	if err != nil {
		return fmt.Errorf("list volumes in pool %s: %w", p.cfg.Pool, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		// " kaas1-base-41bcc932….qcow2   /var/lib/libvirt/images/kaas1-base-41bcc932….qcow2"
		name, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !strings.HasPrefix(name, clusterID+"-base-") || keep[name] {
			continue
		}
		p.run.Emit(clusterID, "info", fmt.Sprintf("an earlier attempt was interrupted while importing a golden image - removing the partial copy %s", name))
		if err := virsh("vol-delete", "--pool", p.cfg.Pool, name); err != nil {
			return fmt.Errorf("remove partial image %s: %w", name, err)
		}
	}
	return nil
}

// vars renders the module's inputs. staged maps a LOCAL golden-image path to the path the same image
// occupies in the hypervisor's pool; it is empty for a local hypervisor, where the images the module
// sees are the local paths and the provider imports them itself.
func (p *Provisioner) vars(clusterID string, netSpec provision.NetworkSpec, specs []provision.NodeSpec, images map[string]nodeImage, staged map[string]string) tfvars {
	mode := netSpec.Mode
	if mode == "" {
		mode = "nat"
	}
	// In preloaded mode every image the module is handed must be a path IN THE POOL, since that is
	// what a node's root volume backs onto. remote() does that translation; locally it is identity.
	remote := func(local string) string {
		if p, ok := staged[local]; ok {
			return p
		}
		return local
	}
	v := tfvars{
		ClusterName:      clusterID,
		LibvirtURI:       p.cfg.LibvirtURI,
		Pool:             p.cfg.Pool,
		NetworkCIDR:      netSpec.CIDR,
		NetworkMode:      mode,
		BaseImage:        remote(p.cfg.BaseImage),
		PreloadedImages:  p.cfg.Stager != nil,
		SSHAuthorizedKey: strings.TrimSpace(p.cfg.SSHPublicKey),
	}
	for _, s := range specs {
		img := images[s.VMName]
		disks := make([]tfvDisk, 0, len(s.Disks))
		for _, d := range s.Disks {
			disks = append(disks, tfvDisk{Name: d.Name, SizeGB: d.SizeGB, WWN: d.WWN})
		}
		// An unresolved image stays empty so the module applies its own base_image fallback; a
		// resolved one is translated to the hypervisor's copy when there is one.
		if img.path != "" && !img.cloned {
			img.path = remote(img.path)
		}
		v.Nodes = append(v.Nodes, tfvNode{
			Name: s.VMName, Role: string(s.Role), CPUs: s.CPUs, MemMB: s.MemMB, DiskGB: s.DiskGB,
			Image: img.path, ExtraDisks: disks,
		})
	}
	return v
}

// stageImages uploads every distinct golden image this cluster's new nodes need into the hypervisor's
// storage pool, and returns local path → hypervisor path for each. A no-op without a Stager (the
// local hypervisor, where the provider imports images itself over the unix socket), which returns an
// empty map - and an empty map is what makes vars' translation the identity there.
//
// Each image is staged once for the whole platform, not once per cluster: the second cluster to use
// an image finds it already there and provisions with no upload at all. Idempotent, so a reconcile
// retry after a failed/killed upload simply resumes the work by redoing it.
func (p *Provisioner) stageImages(ctx context.Context, clusterID string, images map[string]nodeImage) (map[string]string, error) {
	if p.cfg.Stager == nil {
		return nil, nil
	}
	staged := map[string]string{}
	for _, img := range images {
		if img.cloned {
			continue // its disk backs onto a copy that is already there
		}
		path := img.path
		if path == "" {
			path = p.cfg.BaseImage // same fallback the module applies to an empty node image
		}
		if _, done := staged[path]; done {
			continue
		}
		remote, err := p.cfg.Stager.StageImage(ctx, p.cfg.Pool, filepath.Base(path), path, func(line string) {
			p.run.Emit(clusterID, "info", line)
		})
		if err != nil {
			return nil, fmt.Errorf("tofu: stage golden image: %w", err)
		}
		staged[path] = remote
	}
	return staged, nil
}

// resolveImage maps a node's golden-image name (catalog.GoldenImageName, e.g.
// "ubuntu-26.04-k8s-1.36.2.qcow2") to a concrete path under ImageDir when that file exists.
// Otherwise it returns "" so the module falls back to the single BaseImage - keeping single-image
// setups (no ImageDir, or a version whose image hasn't been baked) working unchanged.
func (p *Provisioner) resolveImage(name string) string {
	if name == "" || p.cfg.ImageDir == "" {
		return ""
	}
	path := filepath.Join(p.cfg.ImageDir, name)
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// ImageAvailable reports whether the named golden image can actually be cloned from. Unlike the
// Kubernetes version (which the common role converges over apt), the OS cannot be changed in place,
// so a rolling OS upgrade has no fallback: a missing image must fail loudly rather than silently
// reuse the old base image (which would leave the node on the old OS while the store recorded the
// new one). See resolveImage for the create-time fallback this deliberately does NOT apply here.
func (p *Provisioner) ImageAvailable(name string) error {
	if name == "" {
		return nil // no specific image requested; the module's base_image is fine
	}
	if p.cfg.ImageDir == "" {
		return fmt.Errorf("per-version golden images are not configured (KAAS_IMAGE_DIR unset), so an OS rolling upgrade onto %q is not possible", name)
	}
	path := filepath.Join(p.cfg.ImageDir, name)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("golden image %q not found in %s - build it first (make golden-image OS_NAME=... K8S_VERSION=...); see docs/deploy/golden-images.md", name, p.cfg.ImageDir)
	}
	return nil
}
