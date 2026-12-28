package tofu

import (
	"cmp"
	"context"
	"crypto/md5"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Daniel-Vaz/KaaS-demo/internal/procstream"
	"github.com/Daniel-Vaz/KaaS-demo/internal/provision"
	"github.com/Daniel-Vaz/KaaS-demo/internal/provision/tofurunner"
)

// The names infra/libvirt gives what it creates (a domain's is domainNameFor).
func networkName(clusterID string) string         { return clusterID + "-net" }
func rootVolume(clusterID, vm string) string      { return clusterID + "-" + vm + ".qcow2" }
func cloudInitVolume(clusterID, vm string) string { return clusterID + "-" + vm + "-cloudinit.iso" }
func extraVolume(clusterID, vm, disk string) string {
	return clusterID + "-" + vm + "-" + disk + ".qcow2"
}
func imageVolume(clusterID, image string) string {
	return fmt.Sprintf("%s-base-%x.qcow2", clusterID, md5.Sum([]byte(image)))
}

// removeLeftovers removes what an interrupted apply created in libvirt and OpenTofu has no record of.
//
// OpenTofu writes its state when an apply ends, and before that at most every 20 seconds. A worker that
// is killed, or runs out of time to stop, therefore loses the record of everything the apply had made so
// far: VMs, disks, the network, half an imported image. Every later apply fails on "already exists", and
// the cluster could be neither finished nor fully deleted without someone at a virsh prompt.
//
// The inputs last written say what that apply set out to create, and only those names are considered -
// never "whatever starts with the cluster's ID", which would take an operator's copy of a disk with it.
// Of those, a leftover is what OpenTofu does not record and no node in service can be using:
//
//   - A node in service keeps its VM and root disk, whatever the state says. If the state does not know
//     the node at all, it is not this cluster's state any more - lost, or put back from an old copy -
//     and nothing is touched: what it fails to record IS the running cluster.
//   - An extra disk holds a tenant's data, so it only goes while it is unattached and blank.
//   - An image stays while any disk in the pool reads from it.
//
// Those last two are asked of libvirt, because the state is silent about exactly the disks it lost track
// of. specs are the nodes the cluster should have; with none, it is being deleted and every leftover goes.
func (p *Provisioner) removeLeftovers(ctx context.Context, clusterID string, specs []provision.NodeSpec) error {
	ws := p.run.Workspace(clusterID)
	var last tfvars
	if written, err := p.run.ReadVars(ws, &last); err != nil || !written {
		return err
	}
	st, err := p.run.State(ws)
	if err != nil {
		return err
	}
	running := false
	now := make(map[string]provision.NodeSpec, len(specs))
	for _, s := range specs {
		if s.InService && !st.Has("libvirt_domain", "node", s.VMName) {
			return nil
		}
		running = running || s.InService
		now[s.VMName] = s
	}
	// In this order because a disk can only go once nothing runs on it, and a network once nothing is
	// attached to it.
	if err := p.removeLeftoverVMs(ctx, clusterID, last, now, st); err != nil {
		return err
	}
	if err := p.removeLeftoverDisks(ctx, clusterID, last, now, st); err != nil {
		return err
	}
	if running || st.Has("libvirt_network", "cluster", "") {
		return nil
	}
	return p.removeLeftoverNetwork(ctx, clusterID)
}

func (p *Provisioner) removeLeftoverVMs(ctx context.Context, clusterID string, last tfvars, now map[string]provision.NodeSpec, st tofurunner.State) error {
	var idle []string // nodes that apply was about, and the cluster is not running on
	for _, n := range last.Nodes {
		if !now[n.Name].InService {
			idle = append(idle, n.Name)
		}
	}
	if len(idle) == 0 {
		return nil
	}
	existing, err := p.listClusterDomains(ctx, clusterID)
	if err != nil {
		return fmt.Errorf("list VMs: %w", err)
	}
	records := st.Instances("libvirt_domain", "node")
	for _, vm := range idle {
		domain := domainNameFor(clusterID, vm)
		if !slices.Contains(existing, domain) {
			continue
		}
		// A rebuild cut short leaves a new VM under the old one's name, so the name alone says nothing.
		if record, ok := records[vm]; ok {
			var known struct {
				UUID string `json:"uuid"`
			}
			if err := json.Unmarshal(record, &known); err != nil {
				return fmt.Errorf("read libvirt_domain.node[%q] from the tofu state: %w", vm, err)
			}
			uuid, err := p.virshOutput(ctx, "domuuid", domain)
			if err != nil {
				return fmt.Errorf("identify VM %s: %w", domain, err)
			}
			if known.UUID == "" || strings.EqualFold(uuid, known.UUID) {
				continue
			}
		}
		remove := [][]string{{"undefine", domain}} // leaves its disks alone
		if state, err := p.virshOutput(ctx, "domstate", domain); err != nil {
			return fmt.Errorf("read the state of VM %s: %w", domain, err)
		} else if state != "shut off" {
			remove = [][]string{{"destroy", domain}, {"undefine", domain}}
		}
		if err := p.removeLeftover(ctx, clusterID, "VM "+vm, remove...); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provisioner) removeLeftoverDisks(ctx context.Context, clusterID string, last tfvars, now map[string]provision.NodeSpec, st tofurunner.State) error {
	recorded := map[string]bool{}
	for _, resource := range []string{"base", "node", "cloudinit", "extra"} {
		vols, err := volumes(st, resource)
		if err != nil {
			return err
		}
		for _, v := range vols {
			recorded[v.Name] = true
		}
	}
	var unrecorded []string
	tenants := map[string]bool{} // the extra disks among them
	add := func(volume string) {
		if !recorded[volume] && !slices.Contains(unrecorded, volume) {
			unrecorded = append(unrecorded, volume)
		}
	}
	for _, n := range last.Nodes {
		inService := now[n.Name].InService
		if !inService {
			add(rootVolume(clusterID, n.Name))
			add(cloudInitVolume(clusterID, n.Name))
		}
		for _, d := range n.ExtraDisks {
			volume := extraVolume(clusterID, n.Name, d.Name)
			if recorded[volume] {
				continue
			}
			if inService {
				if set, err := p.domainDisks(ctx, domainNameFor(clusterID, n.Name)); err != nil || set.ByWWN[normalizeWWN(d.WWN)] != "" {
					continue // attached, or there is no telling
				}
			}
			tenants[volume] = len(now) > 0
			add(volume)
		}
	}
	// Images last: the disks above read from them. Preloaded ones are shared by every cluster.
	for _, n := range last.Nodes {
		if !last.PreloadedImages {
			add(imageVolume(clusterID, cmp.Or(n.Image, last.BaseImage)))
		}
	}
	if len(unrecorded) == 0 {
		return nil
	}
	list, err := p.virshOutput(ctx, "vol-list", p.cfg.Pool)
	if err != nil {
		return fmt.Errorf("list volumes in pool %s: %w", p.cfg.Pool, err)
	}
	pool := map[string]poolVolume{}
	for _, line := range strings.Split(list, "\n") {
		// " kaas1-dev-cp-0.qcow2   /var/lib/libvirt/images/kaas1-dev-cp-0.qcow2"
		if name, path, _ := strings.Cut(strings.TrimSpace(line), " "); strings.Contains(path, "/") {
			pool[name] = poolVolume{}
		}
	}
	unrecorded = slices.DeleteFunc(unrecorded, func(volume string) bool { _, exists := pool[volume]; return !exists })
	if len(unrecorded) == 0 {
		return nil
	}
	for name := range pool {
		if pool[name], err = p.poolVolume(ctx, name); err != nil {
			return err
		}
	}
	for _, volume := range unrecorded {
		used := tenants[volume] && pool[volume].Allocation > blankVolumeBytes
		for _, other := range pool {
			used = used || filepath.Base(other.BackingStore.Path) == volume
		}
		if used {
			continue
		}
		if err := p.removeLeftover(ctx, clusterID, "disk "+volume, []string{"vol-delete", "--pool", p.cfg.Pool, volume}); err != nil {
			return err
		}
		delete(pool, volume)
	}
	return nil
}

// blankVolumeBytes is more than a qcow2 volume nothing was ever written to occupies (200 KB, whatever its
// capacity) and less than the smallest filesystem does (over 1.3 MB).
const blankVolumeBytes = 1 << 20

// poolVolume is what libvirt says about a volume: how much of it was written, and what it reads the rest
// from - for a node's root disk, its image.
type poolVolume struct {
	Allocation   int64 `xml:"allocation"`
	BackingStore struct {
		Path string `xml:"path"`
	} `xml:"backingStore"`
}

func (p *Provisioner) poolVolume(ctx context.Context, name string) (v poolVolume, err error) {
	out, err := p.virshOutput(ctx, "vol-dumpxml", "--pool", p.cfg.Pool, name)
	if err != nil {
		return v, fmt.Errorf("read volume %s: %w", name, err)
	}
	if err := xml.Unmarshal([]byte(out), &v); err != nil {
		return v, fmt.Errorf("parse volume %s: %w", name, err)
	}
	return v, nil
}

func (p *Provisioner) removeLeftoverNetwork(ctx context.Context, clusterID string) error {
	network := networkName(clusterID)
	all, err := p.virshOutput(ctx, "net-list", "--all", "--name")
	if err != nil {
		return fmt.Errorf("list networks: %w", err)
	}
	if !slices.Contains(strings.Fields(all), network) {
		return nil
	}
	active, err := p.virshOutput(ctx, "net-list", "--name")
	if err != nil {
		return fmt.Errorf("list active networks: %w", err)
	}
	remove := [][]string{{"net-undefine", network}}
	if slices.Contains(strings.Fields(active), network) {
		remove = [][]string{{"net-destroy", network}, {"net-undefine", network}}
	}
	return p.removeLeftover(ctx, clusterID, "network "+network, remove...)
}

// removeLeftover says in the timeline what is being removed and why, and runs the virsh commands for it.
func (p *Provisioner) removeLeftover(ctx context.Context, clusterID, what string, commands ...[]string) error {
	p.run.Emit(clusterID, "info", fmt.Sprintf("an earlier attempt was interrupted - removing the %s it left behind", what))
	for _, args := range commands {
		if err := procstream.Run(ctx, "", nil, p.run.EmitFor(clusterID), "virsh", append([]string{"-c", p.cfg.LibvirtURI}, args...)...); err != nil {
			return fmt.Errorf("remove leftover %s: %w", what, err)
		}
	}
	return nil
}

// virshOutput runs a virsh query, whose output is an answer rather than something for the timeline.
func (p *Provisioner) virshOutput(ctx context.Context, args ...string) (string, error) {
	out, err := procstream.Capture(ctx, "", nil, silent, "virsh", append([]string{"-c", p.cfg.LibvirtURI}, args...)...)
	return strings.TrimSpace(string(out)), err
}
