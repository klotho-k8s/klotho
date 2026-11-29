package proxmox

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	gp "github.com/luthermonson/go-proxmox"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
	"github.com/klotho-k8s/klotho/provider/infrastructure"
)

// The teardown finisher on Proxmox.
//
// A self-managed cluster's Cluster API controllers run on the cluster itself,
// so deleting the cluster kills them with the last control plane node and
// strands whatever they had not removed yet. The finisher is `klotho cleanup`,
// one Go code path that reclaims what klotho and the Cluster API Proxmox
// provider created for a cluster from outside it (Cleanup, in cleanup.go). On
// Proxmox the host that runs it after klotho has exited is an unprivileged
// Alpine LXC, the cleanup sidecar: it carries the klotho binary, the cluster's
// CleanupPayload and a credential scoped to the cluster, and its init runs
// `klotho cleanup --from-payload /etc/klotho/cleanup.json` once at boot.
//
// Lifecycle:
//
//   - create: ProvisionCleanupSidecar builds the sidecar's rootfs (Alpine
//     minirootfs + klotho + payload + credential), creates the container
//     stopped on an online node, and drops the one-shot template again. The
//     credential is a privilege-separated API token minted for the cluster
//     whose only ACL at this point is its own container (plus read access to
//     its node), so a stopped sidecar holds nothing it could misuse.
//   - delete (fire-and-forget): LaunchDeletionSidecar widens the token's ACLs
//     to exactly the cluster's VMs (every VM passing the three-gate rule) and
//     the storages their disks and the bootstrap ISO live on, bounds the
//     token's remaining lifetime, and starts the container. A cluster without
//     a sidecar (created by an older klotho, or whose sidecar was lost) gets
//     one provisioned on the spot.
//   - inside: klotho cleanup waits for Cluster API to delete what it can,
//     destroys what remains by the three-gate rule, frees the bootstrap ISO,
//     and finally deletes its own container.
//
// Who deletes the deleter: the sidecar does, as its last act, with a
// force+purge destroy of its own container over the API; Proxmox stops the
// container (killing klotho mid-request) and removes its rootfs and config.
// The token's ACL on /vms/<sidecar> is what permits it. If that request never
// lands (an API outage at the wrong moment), the init shim powers the
// container off and it stays behind, stopped and tagged klotho-sidecar:
// Teardown sweeps every sidecar carrying the cluster's tag, so a later
// `klotho cleanup <cluster>` from any host, or a same-named cluster's delete,
// removes it. The token cannot delete itself (that needs User.Modify); it
// expires on its own after SidecarConfig.TokenTTL, and the next create of a
// cluster with the same name replaces it, which also drops its ACL entries.
//
// Scope of the credential, in Proxmox terms: PVEVMAdmin on /vms/<id> for the
// sidecar and for each VM the finisher may destroy, PVEDatastoreAdmin on
// /storage/<name> for the storages holding those VMs' disks and the bootstrap
// ISO, and PVEAuditor on /nodes/<name> for the nodes involved (task status
// reads). A VM the token cannot see is a VM it cannot delete. When the
// cluster token cannot mint tokens at all (a least-privilege setup), the
// sidecar carries the cluster token itself, as before, and the three-gate
// rule is the only limit.
const (
	// DefaultAlpineRootfsURL is the Alpine minirootfs klotho fetches, bakes
	// the finisher into, and uploads as a one-shot container template. It is an
	// official Alpine release tarball served over HTTPS.
	DefaultAlpineRootfsURL = "https://dl-cdn.alpinelinux.org/alpine/v3.21/releases/x86_64/alpine-minirootfs-3.21.3-x86_64.tar.gz"
	// DefaultAlpineRootfsSHA256 is empty: the default path trusts HTTPS to the
	// official mirror and does not verify a pinned digest, so a mirror bump
	// does not wedge create. Pin SidecarConfig.AlpineRootfsSHA256 (with a
	// matching URL) to require verification.
	DefaultAlpineRootfsSHA256 = ""
	// DefaultSidecarTokenTTL bounds the sidecar token's lifetime once a delete
	// has started it. The token self-expires, capping the credential's life
	// even if the sidecar is interrupted before it removes itself.
	DefaultSidecarTokenTTL = 30 * time.Minute
	// DefaultSidecarMemoryMiB sizes the sidecar container; the klotho binary
	// is a statically linked Go program with every provider SDK in it (about
	// 200 MB), and the container holds it only for the minutes a delete takes.
	DefaultSidecarMemoryMiB = 512
	// DefaultSidecarRootfsGiB sizes the sidecar's throwaway rootfs.
	DefaultSidecarRootfsGiB = 1

	// SidecarTag marks the sidecar container so it is recognisable and never
	// mistaken for a cluster node (it is not a <klotho-cluster> VM).
	SidecarTag = "klotho-sidecar"

	// Paths inside the sidecar's rootfs (no leading slash: tar entries).
	sidecarBinaryPath  = "usr/local/bin/klotho"
	sidecarInitPath    = "usr/local/bin/klotho-cleanup.sh"
	sidecarPayloadPath = "etc/klotho/cleanup.json"
	sidecarEnvPath     = "etc/klotho/cleanup.env"
	sidecarConfigPath  = "etc/klotho/config.yaml"
	sidecarCAPath      = "etc/klotho/pve-ca.pem"

	// Proxmox built-in roles granted to the sidecar's token.
	roleVMAdmin        = "PVEVMAdmin"
	roleDatastoreAdmin = "PVEDatastoreAdmin"
	roleAuditor        = "PVEAuditor"
)

var _ infrastructure.DeletionSidecar = (*Provider)(nil)

// newAPIToken is the POST /access/users/{userid}/token/{tokenid} response.
type newAPIToken struct {
	FullTokenID string `json:"full-tokenid"`
	Value       string `json:"value"`
}

// sidecar is a cleanup sidecar container found by tag.
type sidecar struct {
	node   string
	vmid   int
	name   string
	status string
}

// SidecarTokenName is the name of the API token minted for a cluster's
// cleanup sidecar (on the cluster token's own user). It is deterministic so a
// delete can find the token to scope it, and so a same-named cluster's create
// replaces a stale one.
func SidecarTokenName(cluster string) string { return "klotho-cleanup-" + sanitizeName(cluster) }

// SidecarHostname is the sidecar container's hostname.
func SidecarHostname(cluster string) string { return "klotho-cleanup-" + sanitizeName(cluster) }

// ProvisionCleanupSidecar creates the cluster's cleanup sidecar, stopped, so a
// later fire-and-forget delete only has to start it. Create calls it once the
// bootstrap node is running and the state is saved; a failure is not fatal to
// create (the delete provisions a sidecar on demand, or runs --watch), so the
// error is reported for the log and nothing else. Implements the orchestrator's
// SidecarProvisioner.
func (p *Provider) ProvisionCleanupSidecar(ctx context.Context, state *cluster.State) error {
	if state == nil || state.Spec.Name == "" {
		return errorf("state has no cluster name")
	}
	if existing, err := p.findSidecars(ctx, state.Spec.Name); err == nil && len(existing) > 0 {
		return nil
	}
	_, err := p.createSidecar(ctx, state)
	return err
}

// LaunchDeletionSidecar sets the cluster's cleanup sidecar running so it
// finishes the teardown after klotho exits. It scopes the sidecar's token to
// exactly what the finisher may touch now that the cluster's VMs are known,
// bounds the token's remaining lifetime, and starts the container; a cluster
// without a sidecar gets one provisioned on the spot (started). Implements
// infrastructure.DeletionSidecar.
func (p *Provider) LaunchDeletionSidecar(ctx context.Context, state *cluster.State) error {
	if state == nil || state.Spec.Name == "" {
		return errorf("state has no cluster name")
	}
	if p.cfg.URL == "" || p.cfg.TokenID == "" || p.cfg.Secret == "" {
		return errorf("deletion sidecar needs the Proxmox URL and token; configure proxmox.url/tokenId/secret or use `klotho delete --watch`")
	}
	name := state.Spec.Name
	sidecars, err := p.findSidecars(ctx, name)
	if err != nil {
		return err
	}
	var sc *sidecar
	for _, s := range sidecars {
		if s.status != "" && s.status != "unknown" {
			sc = s
			break
		}
	}
	if sc == nil {
		// Provisioned stopped, like at create, so the token is scoped to the
		// cluster's resources below before the finisher ever runs.
		p.log().Info("no cleanup sidecar found for the cluster; provisioning one now", "cluster", name)
		if sc, err = p.createSidecar(ctx, state); err != nil {
			return err
		}
	}
	if err := p.scopeSidecarToken(ctx, state, sc); err != nil {
		return err
	}
	if sc.status == "running" {
		return nil
	}
	upid, err := p.startContainer(ctx, sc.node, sc.vmid)
	if err == nil {
		err = p.wait(ctx, upid)
	}
	if err != nil {
		return fmt.Errorf("starting the cleanup sidecar (container %d on %s): %w", sc.vmid, sc.node, err)
	}
	return nil
}

// createSidecar builds, uploads and creates the cluster's cleanup sidecar,
// stopped, and returns it. The one-shot template is removed again right after
// the container is created: the rootfs is extracted from it then and it is
// never needed again.
func (p *Provider) createSidecar(ctx context.Context, state *cluster.State) (*sidecar, error) {
	if p.cfg.URL == "" || p.cfg.TokenID == "" || p.cfg.Secret == "" {
		return nil, errorf("cleanup sidecar needs the Proxmox URL and token; configure proxmox.url/tokenId/secret")
	}
	spec := &state.Spec
	name := spec.Name
	// The binary first: it is the one input that depends on the host, so a
	// host that cannot supply it fails before anything is created.
	bin, err := p.sidecarBinary(ctx)
	if err != nil {
		return nil, err
	}

	node, err := p.sidecarNode(ctx)
	if err != nil {
		return nil, err
	}
	tmplStorage, err := p.sidecarStorage(ctx, node, "vztmpl", p.cfg.Sidecar.TemplateStorage)
	if err != nil {
		return nil, fmt.Errorf("choosing a template storage for the cleanup sidecar: %w", err)
	}
	rootfsStorage := firstNonEmpty(p.cfg.Sidecar.RootfsStorage, p.cfg.Sidecar.TemplateStorage)
	rootfsStorage, err = p.sidecarStorage(ctx, node, "rootdir", rootfsStorage)
	if err != nil {
		return nil, fmt.Errorf("choosing a rootfs storage for the cleanup sidecar: %w", err)
	}
	vmid, err := p.nextID(ctx)
	if err != nil {
		return nil, fmt.Errorf("allocating a VMID for the cleanup sidecar: %w", err)
	}

	cred := p.sidecarCredential(ctx, name)
	if cred.minted {
		// The only thing a stopped sidecar may touch is itself (the ACL path
		// need not exist yet), plus the storage its template lands on, which
		// doubles as the proof that the cluster token can grant on storages at
		// all (the delete needs that for the bootstrap ISO). A cluster token
		// that cannot grant either cannot scope a sidecar: the sidecar then
		// carries the cluster token instead, and the minted one is dropped.
		required := map[string]string{
			"/vms/" + strconv.Itoa(vmid): roleVMAdmin,
			"/storage/" + tmplStorage:    roleDatastoreAdmin,
		}
		for path, role := range required {
			if err := p.grant(ctx, cred.tokenID, path, role); err != nil {
				p.log().Warn("cluster token cannot scope the sidecar token; the sidecar carries the cluster token instead",
					"cluster", name, "path", path, "err", err)
				p.revokeSidecarToken(ctx, name)
				cred = sidecarCredential{tokenID: p.cfg.TokenID, secret: p.cfg.Secret}
				break
			}
		}
	}
	if cred.minted {
		// Read access to the node is a courtesy for task-status reads (a token
		// may read its own tasks regardless), so a token that cannot grant on
		// /nodes does not lose the scoped sidecar over it.
		if err := p.grant(ctx, cred.tokenID, "/nodes/"+node, roleAuditor); err != nil {
			p.log().Warn("sidecar token not granted read access to its node; task reads rely on task ownership", "cluster", name, "node", node, "err", err)
		}
	}

	net := p.sidecarNetwork(spec)
	payload := p.sidecarPayload(state, node, vmid)
	files, err := p.sidecarFiles(bin, payload, cred, net)
	if err != nil {
		return nil, err
	}
	tmpl, err := p.buildSidecarTemplate(ctx, files)
	if err != nil {
		return nil, fmt.Errorf("building the cleanup sidecar template: %w", err)
	}
	templateFile := fmt.Sprintf("klotho-cleanup-%s-%d.tar.gz", sanitizeName(name), vmid)
	tmplVolid, err := p.uploadVZTmpl(ctx, node, tmplStorage, templateFile, tmpl)
	if err != nil {
		return nil, fmt.Errorf("uploading the cleanup sidecar template: %w", err)
	}
	// From here on the template is dropped whatever happens: it exists only
	// to be extracted into the container's rootfs.
	defer func() {
		if upid, derr := p.deleteVolume(ctx, node, tmplStorage, tmplVolid); derr == nil {
			_ = p.wait(ctx, upid)
		}
	}()

	if err := p.createSidecarContainer(ctx, sidecarSpec{
		node: node, vmid: vmid, clusterName: name, ostemplate: tmplVolid,
		rootfsStorage: rootfsStorage, bridge: p.sidecarBridge(), net: net,
	}); err != nil {
		return nil, fmt.Errorf("creating the cleanup sidecar container: %w", err)
	}
	p.log().Info("cleanup sidecar provisioned", "cluster", name, "node", node, "vmid", vmid, "scopedToken", cred.minted)
	return &sidecar{node: node, vmid: vmid, name: SidecarHostname(name), status: "stopped"}, nil
}

// sidecarPayload is the cleanup.Payload baked into the sidecar: the cluster's
// teardown record (the one the orchestrator wrote to state, or an equivalent
// built here: cluster, provider, klotho tag, a TCP watch on the API endpoint,
// enriched with the configured denylist), plus the sidecar's own identity in
// the locus so the finisher deletes it last.
func (p *Provider) sidecarPayload(state *cluster.State, node string, vmid int) cleanup.Payload {
	var pl cleanup.Payload
	if state.Cleanup != nil {
		pl = *state.Cleanup
	} else {
		pl = cleanup.Payload{
			Version:  cleanup.PayloadVersion,
			Cluster:  state.Spec.Name,
			Provider: ProviderName,
			Tag:      cleanup.TagFor(state.Spec.Name),
			Watch:    cleanup.WatchHint{Kind: cleanup.WatchNone},
		}
		ep := state.Endpoint
		if state.ClientEndpoint.Host != "" {
			ep = state.ClientEndpoint
		}
		if ep.Host != "" && ep.Port != 0 {
			pl.Watch = cleanup.WatchHint{Kind: cleanup.WatchTCP, Address: net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port))}
		}
		pl = p.EnrichCleanupPayload(state, pl)
	}
	locus := make(map[string]string, len(pl.Locus)+2)
	for k, v := range pl.Locus {
		locus[k] = v
	}
	locus[LocusSidecarNode] = node
	locus[LocusSidecarVMID] = strconv.Itoa(vmid)
	pl.Locus = locus
	return pl
}

// sidecarFiles renders everything baked into the rootfs besides the base
// image: the klotho binary, the init shim, the payload, the credential and
// network (an env file), a klotho configuration, and the CA when one is
// configured.
func (p *Provider) sidecarFiles(bin []byte, payload cleanup.Payload, cred sidecarCredential, net sidecarNet) ([]rootfsFile, error) {
	payloadJSON, err := payload.Marshal()
	if err != nil {
		return nil, fmt.Errorf("encoding the cleanup payload: %w", err)
	}
	insecure := "0"
	if p.cfg.Insecure {
		insecure = "1"
	}
	env := map[string]string{
		"KLOTHO_PROXMOX_URL":      p.cfg.URL,
		"KLOTHO_PROXMOX_TOKEN_ID": cred.tokenID,
		"KLOTHO_PROXMOX_SECRET":   cred.secret,
		"KLOTHO_PROXMOX_INSECURE": insecure,
		"KLOTHO_CONFIG":           "/" + sidecarConfigPath,
		"KLOTHO_PAYLOAD":          "/" + sidecarPayloadPath,
		"HOME":                    "/root",
	}
	if net.static {
		env[envNetIP] = net.ip
		env[envNetPrefix] = strconv.Itoa(net.prefix)
		if net.gateway != "" {
			env[envNetGW] = net.gateway
		}
		if net.dns != "" {
			env[envNetDNS] = net.dns
		}
	}
	// The baked configuration keeps `klotho cleanup` off every other backend:
	// it reads its payload from a file and needs only the Proxmox connection,
	// which comes from the environment.
	cfg := "# klotho cleanup sidecar configuration; the connection comes from the environment.\n" +
		"backend: file\nstateDir: /var/lib/klotho\nencryption:\n  plain: true\n"
	if len(p.cfg.CACert) > 0 {
		cfg += "proxmox:\n  caCertFile: /" + sidecarCAPath + "\n"
	}
	// Normalize line endings: the shim is embedded from the working tree and
	// runs under BusyBox sh in the container, which rejects CRLF.
	shim := bytes.ReplaceAll(sidecarInitScript, []byte("\r\n"), []byte("\n"))
	files := []rootfsFile{
		{path: sidecarBinaryPath, mode: 0o755, data: bin},
		{path: sidecarInitPath, mode: 0o755, data: shim},
		{path: sidecarPayloadPath, mode: 0o600, data: payloadJSON},
		{path: sidecarEnvPath, mode: 0o600, data: renderEnvFile(env)},
		{path: sidecarConfigPath, mode: 0o644, data: []byte(cfg)},
	}
	if len(p.cfg.CACert) > 0 {
		files = append(files, rootfsFile{path: sidecarCAPath, mode: 0o644, data: p.cfg.CACert})
	}
	return files, nil
}

// sidecarBinary returns the klotho binary baked into the sidecar: the
// configured linux/amd64 build, or this very executable when the host is
// linux/amd64 already. It must be a static x86-64 ELF (CGO_ENABLED=0) since
// the sidecar is an x86_64 Alpine (musl) container; a wrong file is refused
// here rather than failing at the sidecar's first boot.
func (p *Provider) sidecarBinary(ctx context.Context) ([]byte, error) {
	var (
		data []byte
		err  error
		from string
	)
	switch {
	case p.binarySource != nil:
		data, err = p.binarySource(ctx)
		from = "binary source"
	case p.cfg.Sidecar.KlothoBinary != "":
		from = p.cfg.Sidecar.KlothoBinary
		data, err = os.ReadFile(from)
	case runtime.GOOS == "linux" && runtime.GOARCH == "amd64":
		if from, err = os.Executable(); err == nil {
			data, err = os.ReadFile(from)
		}
	default:
		return nil, errorf("the cleanup sidecar needs a linux/amd64 klotho binary and this host is %s/%s; set proxmox.sidecar.klothoBinary to a `GOOS=linux GOARCH=amd64 CGO_ENABLED=0` build", runtime.GOOS, runtime.GOARCH)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the klotho binary for the cleanup sidecar (%s): %w", from, err)
	}
	if err := checkLinuxAMD64ELF(data); err != nil {
		return nil, errorf("klotho binary for the cleanup sidecar (%s): %v", from, err)
	}
	return data, nil
}

// checkLinuxAMD64ELF rejects anything but a 64-bit little-endian x86-64 ELF.
func checkLinuxAMD64ELF(b []byte) error {
	switch {
	case len(b) < 20 || string(b[:4]) != "\x7fELF":
		return errors.New("not an ELF executable")
	case b[4] != 2:
		return errors.New("not a 64-bit ELF")
	case b[5] != 1:
		return errors.New("not a little-endian ELF")
	case binary.LittleEndian.Uint16(b[18:20]) != 0x3e:
		return errors.New("not an x86-64 ELF")
	}
	return nil
}

// findSidecars returns the cluster's cleanup sidecars: every LXC carrying both
// the cluster's tag and SidecarTag, lowest VMID first.
func (p *Provider) findSidecars(ctx context.Context, cluster string) ([]*sidecar, error) {
	res, err := p.resources(ctx, resourceVM)
	if err != nil {
		return nil, err
	}
	tag := Tag(cluster)
	var out []*sidecar
	for _, r := range res {
		if r.Type == "lxc" && resHasTag(r, tag) && resHasTag(r, SidecarTag) {
			out = append(out, &sidecar{node: r.Node, vmid: int(r.VMID), name: r.Name, status: r.Status})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].vmid < out[j].vmid })
	return out, nil
}

// sidecarNode picks the online node the sidecar runs on: the configured Node
// when it is online, otherwise the first online node.
func (p *Provider) sidecarNode(ctx context.Context) (string, error) {
	nodes, err := p.onlineNodes(ctx)
	if err != nil {
		return "", err
	}
	if len(nodes) == 0 {
		return "", errorf("no online node to run the cleanup sidecar on")
	}
	if p.cfg.Node != "" {
		for _, n := range nodes {
			if n.Node == p.cfg.Node {
				return p.cfg.Node, nil
			}
		}
	}
	return nodes[0].Node, nil
}

// sidecarStorage returns override when it is an active storage on node that
// allows content, or the first such storage otherwise.
func (p *Provider) sidecarStorage(ctx context.Context, node, content, override string) (string, error) {
	storages, err := p.client.NodeRef(node).Storages(ctx)
	if err != nil {
		return "", err
	}
	var candidates []string
	for _, s := range storages {
		if s.Active == 0 || !storageSupports(s, content) {
			continue
		}
		if override != "" && s.Name == override {
			return override, nil
		}
		candidates = append(candidates, s.Name)
	}
	if override != "" {
		return "", errorf("storage %q on node %s is not active or does not allow %s content", override, node, content)
	}
	if len(candidates) == 0 {
		return "", errorf("no active storage on node %s allows %s content", node, content)
	}
	sort.Strings(candidates)
	return candidates[0], nil
}

// sidecarBridge is the bridge the sidecar's interface attaches to.
func (p *Provider) sidecarBridge() string {
	return firstNonEmpty(p.cfg.Sidecar.Bridge, p.cfg.Bridge, DefaultBridge)
}

// sidecarNet is the sidecar container's addressing: a static address derived
// from the cluster's network variables or configured explicitly, or DHCP when
// neither is available.
type sidecarNet struct {
	static  bool
	ip      string // address without prefix, e.g. 192.168.1.221
	prefix  int
	gateway string
	dns     string
}

// net0 renders the LXC net0 value for this addressing on bridge.
func (n sidecarNet) net0(bridge string) string {
	if !n.static {
		return fmt.Sprintf("name=eth0,bridge=%s,ip=dhcp", bridge)
	}
	s := fmt.Sprintf("name=eth0,bridge=%s,ip=%s/%d", bridge, n.ip, n.prefix)
	if n.gateway != "" {
		s += ",gw=" + n.gateway
	}
	return s
}

// sidecarNetwork determines how the sidecar addresses itself. SidecarConfig.IP
// wins; otherwise a free address is derived from the cluster's node range. When
// neither yields an address it returns DHCP addressing (static=false), so
// environments that do run DHCP keep working.
func (p *Provider) sidecarNetwork(spec *cluster.Spec) sidecarNet {
	s := p.cfg.Sidecar
	vars := map[string]string{}
	if spec != nil {
		vars = spec.Variables
	}
	gateway := firstNonEmpty(s.Gateway, vars[VarGateway])
	dns := firstNonEmpty(s.DNS, firstListItem(vars[VarDNSServers]))
	prefix := atoiOr(vars[VarIPPrefix], 0)

	// Explicit sidecar.ip wins; it may be "ip/prefix" or a bare address (prefix
	// then taken from IP_PREFIX).
	if s.IP != "" {
		ip, p2 := splitCIDR(s.IP)
		if p2 > 0 {
			prefix = p2
		}
		if ip != "" && prefix > 0 {
			return sidecarNet{static: true, ip: ip, prefix: prefix, gateway: gateway, dns: dns}
		}
	}

	// Derive a free address: the one just above the IPAM pool's top, which the
	// pool never hands to a node, kept inside the subnet and off the gateway
	// and control-plane endpoint.
	if ip := deriveSidecarIP(vars[VarNodeIPRanges], prefix, vars[VarEndpointIP], gateway); ip != "" && prefix > 0 {
		return sidecarNet{static: true, ip: ip, prefix: prefix, gateway: gateway, dns: dns}
	}

	return sidecarNet{static: false}
}

// firstListItem returns the first element of a bracketed, comma-separated list
// variable such as DNS_SERVERS ("[192.168.1.1,192.168.1.2]" -> "192.168.1.1").
func firstListItem(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "[")
	v = strings.TrimSuffix(v, "]")
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

// splitCIDR splits "ip/prefix" into its address and prefix; a bare address
// returns prefix 0.
func splitCIDR(v string) (string, int) {
	v = strings.TrimSpace(v)
	if ip, pfx, ok := strings.Cut(v, "/"); ok {
		return strings.TrimSpace(ip), atoiOr(pfx, 0)
	}
	return v, 0
}

func atoiOr(v string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}

// deriveSidecarIP returns a free IPv4 address for the sidecar derived from the
// cluster's NODE_IP_RANGES: the address just above the first range's top (and,
// failing that, just below its bottom), kept within the /prefix subnet and off
// the network, broadcast, gateway and control-plane endpoint addresses. An
// address outside the pool cannot collide with a live cluster node, which is
// addressed from inside it.
func deriveSidecarIP(nodeRanges string, prefix int, endpointIP, gateway string) string {
	if prefix <= 0 || prefix > 32 {
		return ""
	}
	start, end := firstRange(nodeRanges)
	avoid := map[string]bool{}
	for _, a := range []string{endpointIP, gateway} {
		if a != "" {
			avoid[a] = true
		}
	}
	pick := func(seed string, next func(netip.Addr) netip.Addr) string {
		addr, err := netip.ParseAddr(seed)
		if err != nil || !addr.Is4() {
			return ""
		}
		pfx, err := addr.Prefix(prefix)
		if err != nil {
			return ""
		}
		network := pfx.Masked().Addr()
		broadcast := lastAddr(pfx)
		for cand, i := next(addr), 0; cand.IsValid() && i < 16; cand, i = next(cand), i+1 {
			if !pfx.Contains(cand) || cand == network || cand == broadcast || avoid[cand.String()] {
				continue
			}
			return cand.String()
		}
		return ""
	}
	if ip := pick(end, netip.Addr.Next); ip != "" {
		return ip
	}
	return pick(start, netip.Addr.Prev)
}

// firstRange parses the first entry of a NODE_IP_RANGES value
// ("[192.168.1.200-192.168.1.220]") into its start and end addresses. A single
// address returns it as both ends.
func firstRange(v string) (start, end string) {
	v = firstListItem(v)
	if lo, hi, ok := strings.Cut(v, "-"); ok {
		return strings.TrimSpace(lo), strings.TrimSpace(hi)
	}
	return v, v
}

// lastAddr returns the broadcast address of an IPv4 prefix.
func lastAddr(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	v := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
	if host := 32 - p.Bits(); host > 0 {
		v |= (uint32(1) << host) - 1
	}
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// sidecarCredential is what the sidecar authenticates with: a token minted
// for the cluster (minted=true, scoped by ACLs) or, when minting is not
// possible, the cluster token itself.
type sidecarCredential struct {
	tokenID, secret string
	minted          bool
}

// sidecarCredential mints the cluster's sidecar token on the cluster token's
// own user: privilege-separated (it has no permissions until ACLs grant them)
// and without expiry (it must outlive the cluster; LaunchDeletionSidecar
// bounds it when the delete starts). A stale token of the same name, left by
// an earlier cluster of this name, is replaced, which also drops its ACLs;
// expired sidecar tokens of other clusters are pruned on the way. Best
// effort: a token that cannot mint tokens falls back to the cluster token, so
// the sidecar always carries a working credential.
func (p *Provider) sidecarCredential(ctx context.Context, clusterName string) sidecarCredential {
	fallback := sidecarCredential{tokenID: p.cfg.TokenID, secret: p.cfg.Secret}
	userID, _, ok := strings.Cut(p.cfg.TokenID, "!")
	if !ok || userID == "" {
		return fallback
	}
	p.pruneSidecarTokens(ctx, userID, clusterName)
	tokenName := SidecarTokenName(clusterName)
	body := map[string]string{
		"privsep": "1",
		"comment": "klotho cleanup sidecar token for cluster " + clusterName + "; scoped by ACL, bounded at delete",
	}
	var nt newAPIToken
	if err := p.client.Post(ctx, tokenPath(userID, tokenName), body, &nt); err != nil || nt.FullTokenID == "" || nt.Value == "" {
		p.log().Warn("could not mint a scoped token for the cleanup sidecar; it carries the cluster token instead", "cluster", clusterName, "err", err)
		return fallback
	}
	return sidecarCredential{tokenID: nt.FullTokenID, secret: nt.Value, minted: true}
}

// sidecarTokenPrefixes are the names klotho has minted sidecar tokens under:
// the current one, and the one the former shell-sweep sidecar used.
var sidecarTokenPrefixes = []string{"klotho-cleanup-", "klotho-del-"}

// pruneSidecarTokens deletes the token a previous cluster of this name left
// behind and every klotho sidecar token that has expired, best effort.
// Deleting a token also removes its ACL entries.
func (p *Provider) pruneSidecarTokens(ctx context.Context, userID, clusterName string) {
	var tokens []struct {
		TokenID string `json:"tokenid"`
		Expire  int64  `json:"expire"`
	}
	if err := p.client.Get(ctx, "/access/users/"+userID+"/token", &tokens); err != nil {
		return
	}
	now := time.Now().Unix()
	own := SidecarTokenName(clusterName)
	for _, t := range tokens {
		ours := false
		for _, prefix := range sidecarTokenPrefixes {
			ours = ours || strings.HasPrefix(t.TokenID, prefix)
		}
		if !ours {
			continue
		}
		if t.TokenID == own || (t.Expire > 0 && t.Expire < now) {
			_ = p.client.Delete(ctx, tokenPath(userID, t.TokenID), nil)
		}
	}
}

func tokenPath(userID, tokenName string) string {
	return fmt.Sprintf("/access/users/%s/token/%s", userID, tokenName)
}

// revokeSidecarToken deletes the cluster's sidecar token (and so its ACLs),
// best effort.
func (p *Provider) revokeSidecarToken(ctx context.Context, clusterName string) {
	if userID, _, ok := strings.Cut(p.cfg.TokenID, "!"); ok && userID != "" {
		_ = p.client.Delete(ctx, tokenPath(userID, SidecarTokenName(clusterName)), nil)
	}
}

// scopeSidecarToken widens the sidecar token's ACLs to exactly what the
// finisher may touch now that the delete has started: every VM of the cluster
// that passes the three-gate rule, the storages their disks live on, the
// storages holding the bootstrap ISO, and the nodes involved (read-only). It
// then bounds the token's remaining lifetime. A sidecar that carries the
// cluster token (no minted token exists) needs no scoping and is left alone.
func (p *Provider) scopeSidecarToken(ctx context.Context, state *cluster.State, sc *sidecar) error {
	clusterName := state.Spec.Name
	userID, _, ok := strings.Cut(p.cfg.TokenID, "!")
	if !ok || userID == "" {
		return nil
	}
	tokenName := SidecarTokenName(clusterName)
	var tok struct {
		Privsep gp.IntOrBool `json:"privsep"`
	}
	if err := p.client.Get(ctx, tokenPath(userID, tokenName), &tok); err != nil {
		// No scoped token: the sidecar was provisioned with the cluster token.
		return nil
	}
	tokenID := userID + "!" + tokenName

	// The same enumeration and gates the finisher will apply, minus the wait
	// for Cluster API: what would be deleted now is what the token may reach.
	payload := p.sidecarPayload(state, sc.node, sc.vmid)
	cands, err := (&finisherDriver{p: p}).Enumerate(ctx, payload)
	if err != nil {
		return fmt.Errorf("listing the cluster's resources to scope the sidecar token: %w", err)
	}
	guests, err := p.resources(ctx, resourceVM)
	if err != nil {
		return fmt.Errorf("listing guests to scope the sidecar token: %w", err)
	}
	nodeOf := map[string]*gp.ClusterResource{}
	for _, g := range guests {
		nodeOf[strconv.FormatUint(g.VMID, 10)] = g
	}
	isos, err := p.findISOs(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("locating the bootstrap ISO to scope the sidecar token: %w", err)
	}
	grants := map[string]string{
		"/vms/" + strconv.Itoa(sc.vmid): roleVMAdmin,
		"/nodes/" + sc.node:             roleAuditor,
	}
	for _, c := range cands {
		if cleanup.Decide(payload, c).Action != cleanup.ActionDelete {
			continue
		}
		switch c.Kind {
		case ResourceKindVM, ResourceKindSidecar:
			grants["/vms/"+c.ID] = roleVMAdmin
			g := nodeOf[c.ID]
			if g == nil {
				continue
			}
			grants["/nodes/"+g.Node] = roleAuditor
			if c.Kind != ResourceKindVM {
				continue
			}
			// The VM's disks: destroying a VM frees them on their storage.
			if cfg, err := p.readVMConfig(ctx, g.Node, int(g.VMID)); err == nil {
				for _, st := range diskStorages(cfg) {
					grants["/storage/"+st] = roleDatastoreAdmin
				}
			}
		case ResourceKindISO:
			for _, iso := range isos {
				if iso.volid == c.ID {
					grants["/storage/"+iso.storage] = roleDatastoreAdmin
					grants["/nodes/"+iso.node] = roleAuditor
				}
			}
		}
	}
	paths := make([]string, 0, len(grants))
	for path := range grants {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	// A grant that fails leaves that resource out of the sidecar's reach: the
	// finisher keeps what it cannot see, which is the fail-safe outcome, and
	// `klotho cleanup <cluster>` from a host still reclaims it. Only the
	// read-only node grants are expected to fail on a token without Sys
	// permissions; everything else is reported.
	var ungranted []string
	for _, path := range paths {
		if err := p.grant(ctx, tokenID, path, grants[path]); err != nil {
			if strings.HasPrefix(path, "/nodes/") {
				continue
			}
			ungranted = append(ungranted, path)
			p.log().Warn("sidecar token not granted; the finisher will keep this resource", "cluster", clusterName, "path", path, "err", err)
		}
	}
	if len(ungranted) > 0 {
		p.log().Warn("the cleanup sidecar cannot reach every resource of the cluster; reclaim leftovers with `klotho cleanup` from a host",
			"cluster", clusterName, "paths", ungranted)
	}

	ttl := p.cfg.Sidecar.TokenTTL
	if ttl <= 0 {
		ttl = DefaultSidecarTokenTTL
	}
	expire := map[string]string{"expire": strconv.FormatInt(time.Now().Add(ttl).Unix(), 10)}
	if err := p.client.Put(ctx, tokenPath(userID, tokenName), expire, nil); err != nil {
		return fmt.Errorf("bounding the sidecar token's lifetime: %w", err)
	}
	p.log().Info("cleanup sidecar token scoped", "cluster", clusterName, "token", tokenID, "paths", len(paths), "ttl", ttl)
	return nil
}

// grant adds an ACL entry giving tokenID role on path (propagating).
func (p *Provider) grant(ctx context.Context, tokenID, path, role string) error {
	return p.client.UpdateACL(ctx, gp.ACLOptions{Path: path, Roles: role, Tokens: tokenID, Propagate: true})
}

// uploadVZTmpl uploads data as a vztmpl (container template) to storage on
// node and returns its volume ID.
func (p *Provider) uploadVZTmpl(ctx context.Context, node, storage, filename string, data []byte) (string, error) {
	if _, err := p.storageRef(node, storage); err != nil {
		return "", err
	}
	if filename == "" || strings.ContainsAny(filename, "/\\\r\n\"") {
		return "", fmt.Errorf("proxmox: invalid template filename %q", filename)
	}
	var upid gp.UPID
	err := p.client.UploadReader(fmt.Sprintf("/nodes/%s/storage/%s/upload", node, storage),
		map[string]string{"content": "vztmpl"}, filename, &ctxReader{ctx: ctx, r: bytes.NewReader(data)}, int64(len(data)), &upid)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("proxmox: template upload aborted: %w", ctxErr)
		}
		return "", err
	}
	if s := string(upid); s != "" {
		if err := p.wait(ctx, s); err != nil {
			return "", err
		}
	}
	return storage + ":vztmpl/" + filename, nil
}

// sidecarSpec is the input to createSidecarContainer.
type sidecarSpec struct {
	node          string
	vmid          int
	clusterName   string
	ostemplate    string
	rootfsStorage string
	bridge        string
	net           sidecarNet
}

// createSidecarContainer creates the unprivileged Alpine LXC, stopped. The
// container boots straight into the finisher (see buildSidecarTemplate), so
// starting it is all a delete needs to do.
func (p *Provider) createSidecarContainer(ctx context.Context, s sidecarSpec) error {
	mem := p.cfg.Sidecar.MemoryMiB
	if mem <= 0 {
		mem = DefaultSidecarMemoryMiB
	}
	body := map[string]string{
		"vmid":         strconv.Itoa(s.vmid),
		"ostemplate":   s.ostemplate,
		"hostname":     SidecarHostname(s.clusterName),
		"cores":        "1",
		"memory":       strconv.Itoa(mem),
		"swap":         "0",
		"rootfs":       fmt.Sprintf("%s:%d", s.rootfsStorage, DefaultSidecarRootfsGiB),
		"net0":         s.net.net0(s.bridge),
		"unprivileged": "1",
		"onboot":       "0",
		"start":        "0",
		"tags":         strings.Join([]string{Tag(s.clusterName), SidecarTag}, ";"),
		"description": fmt.Sprintf("klotho cleanup sidecar for cluster %s: runs `klotho cleanup --from-payload` when started "+
			"and destroys itself when done. Started by `klotho delete`; safe to remove if the cluster is gone.", s.clusterName),
	}
	// Set the container's resolver too, so name resolution works even though
	// the finisher usually reaches the API by IP; the init shim writes
	// /etc/resolv.conf as a backstop for custom rootfs images Proxmox does not
	// configure.
	if s.net.static && s.net.dns != "" {
		body["nameserver"] = s.net.dns
	}
	var upid gp.UPID
	if err := p.client.Post(ctx, fmt.Sprintf("/nodes/%s/lxc", s.node), body, &upid); err != nil {
		return err
	}
	if sv := string(upid); sv != "" {
		return p.wait(ctx, sv)
	}
	return nil
}

// sanitizeName reduces a cluster name to the characters Proxmox accepts in a
// token ID and hostname: letters, digits and hyphens, lower-cased.
func sanitizeName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "cluster"
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// sidecarHTTPGet fetches a URL for the sidecar build (the Alpine rootfs); a
// variable so a test can stub it.
var sidecarHTTPGet = func(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("fetching %s: unexpected status %s", url, resp.Status)
	}
	return resp.Body, nil
}
