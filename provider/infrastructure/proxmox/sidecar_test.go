package proxmox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
)

var errPermissionDenied = errors.New("permission check failed (/access/users, User.Modify)")

// fakeELF is a minimal x86-64 little-endian ELF header standing in for the
// klotho binary.
var fakeELF = append([]byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x3e\x00"), []byte("KLOTHO-LINUX-AMD64")...)

// makeRootfs builds a tiny gzip-compressed tar standing in for the Alpine
// minirootfs: just an /etc/inittab and a marker file.
func makeRootfs(t *testing.T, inittab string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	write := func(name string, mode int64, data string) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if inittab != "" {
		write("etc/inittab", 0o644, inittab)
	}
	write("etc/alpine-release", 0o644, "3.21.3\n")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// untar reads a gzip-compressed tar into a name->content map (regular files).
func untar(t *testing.T, data []byte) map[string]string {
	t.Helper()
	gzr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	out := map[string]string{}
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("untar: %v", err)
		}
		if hdr.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			out[strings.TrimPrefix(hdr.Name, "./")] = string(b)
		}
	}
	return out
}

func TestInjectFilesModifiesInittab(t *testing.T) {
	base := makeRootfs(t, "::sysinit:/sbin/openrc sysinit\n::ctrlaltdel:/sbin/reboot\n")
	out, err := injectFiles(bytes.NewReader(base), []rootfsFile{
		{path: sidecarBinaryPath, mode: 0o755, data: []byte("BIN")},
		{path: sidecarInitPath, mode: 0o755, data: []byte("#!/bin/sh\necho shim\n")},
		{path: sidecarEnvPath, mode: 0o600, data: []byte("export KLOTHO_PROXMOX_URL='https://pve'\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	files := untar(t, out)
	if files[sidecarBinaryPath] != "BIN" {
		t.Fatalf("binary not baked in: %q", files[sidecarBinaryPath])
	}
	if !strings.Contains(files[sidecarInitPath], "echo shim") {
		t.Fatalf("shim not baked in: %q", files[sidecarInitPath])
	}
	if !strings.Contains(files[sidecarEnvPath], "KLOTHO_PROXMOX_URL") {
		t.Fatalf("env file not baked in: %q", files[sidecarEnvPath])
	}
	inittab := files["etc/inittab"]
	if !strings.Contains(inittab, "::sysinit:/sbin/openrc sysinit") {
		t.Fatalf("original inittab lines lost: %q", inittab)
	}
	if !strings.Contains(inittab, "::once:/"+sidecarInitPath) {
		t.Fatalf("run-once init line not added: %q", inittab)
	}
}

func TestInjectFilesNoDuplicatePaths(t *testing.T) {
	// A base whose directory entries carry a trailing slash, as a real Alpine
	// minirootfs does ("usr/local/"), must not collide with the baked dirs
	// ("usr/local"): the output has to be free of duplicate paths or a strict
	// unpacker rejects the template.
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, d := range []string{"usr/", "usr/local/", "usr/local/bin/", "etc/"} {
		if err := tw.WriteHeader(&tar.Header{Name: d, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.WriteHeader(&tar.Header{Name: "etc/inittab", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write([]byte("\n"))
	_ = tw.Close()
	_ = gzw.Close()

	out, err := injectFiles(bytes.NewReader(buf.Bytes()), []rootfsFile{
		{path: sidecarBinaryPath, mode: 0o755, data: []byte("b")},
		{path: sidecarPayloadPath, mode: 0o600, data: []byte("{}")},
	})
	if err != nil {
		t.Fatal(err)
	}
	gzr, _ := gzip.NewReader(bytes.NewReader(out))
	seen := map[string]bool{}
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		if seen[name] {
			t.Fatalf("duplicate path in template: %q", name)
		}
		seen[name] = true
	}
	for _, want := range []string{"usr/local/bin", sidecarBinaryPath, "etc/klotho", sidecarPayloadPath} {
		if !seen[want] {
			t.Errorf("missing %q", want)
		}
	}
}

func TestInjectFilesSynthesizesInittab(t *testing.T) {
	base := makeRootfs(t, "") // no inittab in the base
	out, err := injectFiles(bytes.NewReader(base), nil)
	if err != nil {
		t.Fatal(err)
	}
	inittab := untar(t, out)["etc/inittab"]
	if !strings.Contains(inittab, "::once:/"+sidecarInitPath) {
		t.Fatalf("synthesized inittab missing run-once line: %q", inittab)
	}
	if !strings.Contains(inittab, "sysinit") {
		t.Fatalf("synthesized inittab missing sysinit: %q", inittab)
	}
}

func TestRenderEnvFile(t *testing.T) {
	got := string(renderEnvFile(map[string]string{
		"B": "two",
		"A": "has'quote",
	}))
	want := "export A='has'\\''quote'\nexport B='two'\n"
	if got != want {
		t.Fatalf("renderEnvFile = %q, want %q", got, want)
	}
}

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"demo":        "demo",
		"My_Cluster1": "my-cluster1",
		"a.b.c":       "a-b-c",
		"--x--":       "x",
		"!!!":         "cluster",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckLinuxAMD64ELF(t *testing.T) {
	if err := checkLinuxAMD64ELF(fakeELF); err != nil {
		t.Fatalf("fake ELF rejected: %v", err)
	}
	bad := map[string][]byte{
		"windows PE": []byte("MZ\x90\x00this is not an elf at all......."),
		"32-bit":     append([]byte("\x7fELF\x01\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x03\x00"), 'x'),
		"arm64":      append([]byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\xb7\x00"), 'x'),
		"short":      []byte("\x7fELF"),
	}
	for name, b := range bad {
		if err := checkLinuxAMD64ELF(b); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// sidecarProvider wires a provider to the fake with stubbed rootfs and binary
// sources and the connection config the sidecar needs.
func sidecarProvider(t *testing.T, f *fake) *Provider {
	t.Helper()
	client := f.serve(t)
	p := New(client, Config{URL: f.srv.URL, TokenID: testTokenID, Secret: testSecret})
	p.poll = time.Millisecond
	p.taskPoll = time.Millisecond
	p.cleanupPoll = time.Millisecond
	rootfs := makeRootfs(t, "::sysinit:/sbin/openrc sysinit\n")
	p.rootfsSource = func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(rootfs)), nil
	}
	p.binarySource = func(context.Context) ([]byte, error) { return fakeELF, nil }
	return p
}

func sidecarState() *cluster.State {
	return &cluster.State{
		Spec:     cluster.Spec{Name: "demo", Provider: ProviderName},
		Endpoint: cluster.Endpoint{Host: "192.168.1.250", Port: 6443},
	}
}

// sidecarTemplate returns the (dropped) one-shot template the provider
// uploaded for cluster demo, untarred.
func sidecarTemplate(t *testing.T, f *fake) map[string]string {
	t.Helper()
	for volid, data := range f.templates {
		if strings.HasPrefix(volid, "local:vztmpl/klotho-cleanup-demo-") {
			return untar(t, data)
		}
	}
	t.Fatal("sidecar template was never uploaded")
	return nil
}

func hasOp(ops []string, want string) bool {
	for _, op := range ops {
		if op == want {
			return true
		}
	}
	return false
}

func hasACL(f *fake, want string) bool {
	for _, a := range f.acls {
		if a == want {
			return true
		}
	}
	return false
}

func TestProvisionCleanupSidecar(t *testing.T) {
	f := newFake()
	p := sidecarProvider(t, f)

	if err := p.ProvisionCleanupSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}

	if len(f.lxcCreates) != 1 {
		t.Fatalf("expected one container create, got %d", len(f.lxcCreates))
	}
	c := f.lxcCreates[0]
	if c["start"] != "0" {
		t.Errorf("a create-time sidecar must be created stopped: start=%q", c["start"])
	}
	if c["unprivileged"] != "1" {
		t.Errorf("container not unprivileged: %q", c["unprivileged"])
	}
	if c["hostname"] != "klotho-cleanup-demo" {
		t.Errorf("hostname = %q", c["hostname"])
	}
	if !strings.HasPrefix(c["ostemplate"], "local:vztmpl/klotho-cleanup-demo-120") {
		t.Errorf("unexpected ostemplate %q", c["ostemplate"])
	}
	if !strings.Contains(c["tags"], Tag("demo")) || !strings.Contains(c["tags"], SidecarTag) {
		t.Errorf("tags missing cluster/sidecar tag: %q", c["tags"])
	}
	if !strings.Contains(c["net0"], "ip=dhcp") {
		t.Errorf("net0 not dhcp: %q", c["net0"])
	}
	if !strings.HasPrefix(c["rootfs"], "local-lvm:") {
		t.Errorf("rootfs not on the rootdir storage: %q", c["rootfs"])
	}

	// The one-shot template was uploaded, used, and dropped again.
	ops := f.ops()
	const tmpl = "pve1/local:vztmpl/klotho-cleanup-demo-120.tar.gz"
	if !hasOp(ops, "upload "+tmpl) {
		t.Errorf("template not uploaded as a vztmpl: %v", ops)
	}
	if !hasOp(ops, "delete-volume "+tmpl) {
		t.Errorf("one-shot template not deleted after the container was created: %v", ops)
	}

	// The rootfs carries klotho, the payload, the scoped credential and the
	// init wiring; nothing of the old shell sweep.
	files := sidecarTemplate(t, f)
	if files[sidecarBinaryPath] != string(fakeELF) {
		t.Errorf("klotho binary not baked in")
	}
	if !strings.Contains(files[sidecarInitPath], `klotho cleanup --from-payload "$PAYLOAD" --watch`) || !strings.Contains(files[sidecarInitPath], "--yes") {
		t.Errorf("init shim does not run klotho cleanup --watch --yes: %q", files[sidecarInitPath])
	}
	if strings.Contains(files[sidecarInitPath], "/cluster/resources") {
		t.Errorf("init shim still carries sweep logic")
	}
	payload, err := cleanup.Parse([]byte(files[sidecarPayloadPath]))
	if err != nil {
		t.Fatalf("baked payload does not parse as a canonical cleanup payload: %v", err)
	}
	if payload.Cluster != "demo" || payload.Provider != ProviderName || payload.Tag != cleanup.TagFor("demo") {
		t.Errorf("payload = %+v", payload)
	}
	if payload.Watch.Kind != cleanup.WatchTCP || payload.Watch.Address != "192.168.1.250:6443" {
		t.Errorf("payload watch = %+v, want a TCP watch on the API endpoint", payload.Watch)
	}
	if payload.Locus[LocusSidecarNode] != "pve1" || payload.Locus[LocusSidecarVMID] != "120" {
		t.Errorf("payload locus does not name the sidecar itself: %v", payload.Locus)
	}
	env := files[sidecarEnvPath]
	if !strings.Contains(env, "export KLOTHO_PROXMOX_TOKEN_ID='root@pam!klotho-cleanup-demo'") {
		t.Errorf("env did not carry the minted token: %q", env)
	}
	if !strings.Contains(env, "export KLOTHO_PROXMOX_SECRET='minted-secret-0000'") {
		t.Errorf("env did not carry the minted secret: %q", env)
	}
	if !strings.Contains(env, "export KLOTHO_CONFIG='/"+sidecarConfigPath+"'") {
		t.Errorf("env does not point klotho at the baked config: %q", env)
	}
	if !strings.Contains(files[sidecarConfigPath], "backend: file") {
		t.Errorf("baked config = %q", files[sidecarConfigPath])
	}
	if !strings.Contains(files["etc/inittab"], "::once:/"+sidecarInitPath) {
		t.Errorf("inittab not wired: %q", files["etc/inittab"])
	}

	// The token is privilege-separated and, at create time, may touch only
	// its own container and read its node.
	if _, ok := f.tokens["klotho-cleanup-demo"]; !ok {
		t.Errorf("token not minted: %v", f.tokens)
	}
	if !hasACL(f, "/vms/120 PVEVMAdmin root@pam!klotho-cleanup-demo") {
		t.Errorf("ACL on own container missing: %v", f.acls)
	}
	if !hasACL(f, "/nodes/pve1 PVEAuditor root@pam!klotho-cleanup-demo") {
		t.Errorf("ACL on own node missing: %v", f.acls)
	}
	if !hasACL(f, "/storage/local PVEDatastoreAdmin root@pam!klotho-cleanup-demo") {
		t.Errorf("ACL on the template storage missing: %v", f.acls)
	}
	if len(f.acls) != 3 {
		t.Errorf("a create-time sidecar must not be able to reach anything else: %v", f.acls)
	}

	// Provisioning again is a no-op: the sidecar already exists.
	if err := p.ProvisionCleanupSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	if len(f.lxcCreates) != 1 {
		t.Errorf("second provisioning created another sidecar")
	}
}

func TestProvisionCleanupSidecarFallsBackToClusterToken(t *testing.T) {
	f := newFake()
	f.tokenCreateErr = errPermissionDenied
	p := sidecarProvider(t, f)

	if err := p.ProvisionCleanupSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	env := sidecarTemplate(t, f)[sidecarEnvPath]
	if !strings.Contains(env, "export KLOTHO_PROXMOX_TOKEN_ID='"+testTokenID+"'") {
		t.Errorf("fallback did not bake the cluster token: %q", env)
	}
	if len(f.acls) != 0 {
		t.Errorf("no ACLs expected without a minted token: %v", f.acls)
	}
}

func TestProvisionCleanupSidecarFallsBackWhenGrantRefused(t *testing.T) {
	// A cluster token that can mint tokens but cannot grant ACLs (no
	// Permissions.Modify on /vms) cannot scope a sidecar: the minted token is
	// dropped and the sidecar carries the cluster token.
	f := newFake()
	f.fail["acl /vms/120 PVEVMAdmin root@pam!klotho-cleanup-demo"] = errPermissionDenied
	p := sidecarProvider(t, f)
	if err := p.ProvisionCleanupSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	env := sidecarTemplate(t, f)[sidecarEnvPath]
	if !strings.Contains(env, "export KLOTHO_PROXMOX_TOKEN_ID='"+testTokenID+"'") {
		t.Errorf("sidecar did not fall back to the cluster token: %q", env)
	}
	if _, ok := f.tokens["klotho-cleanup-demo"]; ok {
		t.Errorf("minted token not revoked after the fallback: %v", f.tokens)
	}
}

func TestProvisionCleanupSidecarToleratesNodeGrantRefused(t *testing.T) {
	// The read-only node grant is a courtesy: a token without Sys permissions
	// cannot give it, and the sidecar stays scoped without it.
	f := newFake()
	f.fail["acl /nodes/pve1 PVEAuditor root@pam!klotho-cleanup-demo"] = errPermissionDenied
	p := sidecarProvider(t, f)
	if err := p.ProvisionCleanupSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	env := sidecarTemplate(t, f)[sidecarEnvPath]
	if !strings.Contains(env, "export KLOTHO_PROXMOX_TOKEN_ID='root@pam!klotho-cleanup-demo'") {
		t.Errorf("sidecar lost its scoped token over the node grant: %q", env)
	}
	clusterVMs(f)
	if err := p.LaunchDeletionSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatalf("delete must tolerate the node grant failing: %v", err)
	}
	if !hasACL(f, "/vms/9100 PVEVMAdmin root@pam!klotho-cleanup-demo") {
		t.Errorf("VM grants missing: %v", f.acls)
	}
}

func TestProvisionCleanupSidecarReplacesStaleTokens(t *testing.T) {
	f := newFake()
	f.tokens = map[string]int64{
		"klotho-cleanup-demo":  0,                                  // left by an earlier cluster of this name
		"klotho-cleanup-old":   time.Now().Add(-time.Hour).Unix(), // expired, another cluster's
		"klotho-cleanup-live":  time.Now().Add(time.Hour).Unix(),  // still bounded and live
		"klotho-cleanup-fresh": 0,                                  // another cluster's, unbounded
		"klotho-del-x-1a2b3c":  time.Now().Add(-time.Hour).Unix(), // expired, from the former shell sweep
		"something-else":       time.Now().Add(-time.Hour).Unix(), // not ours
	}
	p := sidecarProvider(t, f)
	if err := p.ProvisionCleanupSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	ops := f.ops()
	for _, stale := range []string{"klotho-cleanup-demo", "klotho-cleanup-old", "klotho-del-x-1a2b3c"} {
		if !hasOp(ops, "delete-token root@pam!"+stale) {
			t.Errorf("stale token %s not pruned: %v", stale, ops)
		}
	}
	for _, keep := range []string{"klotho-cleanup-live", "klotho-cleanup-fresh", "something-else"} {
		if _, ok := f.tokens[keep]; !ok {
			t.Errorf("token %s must survive", keep)
		}
	}
	if _, ok := f.tokens["klotho-cleanup-demo"]; !ok {
		t.Errorf("fresh token for demo not minted")
	}
}

func TestProvisionCleanupSidecarRejectsWrongBinary(t *testing.T) {
	f := newFake()
	p := sidecarProvider(t, f)
	p.binarySource = func(context.Context) ([]byte, error) { return []byte("MZ\x90\x00 a windows executable........"), nil }
	err := p.ProvisionCleanupSidecar(t.Context(), sidecarState())
	if err == nil || !strings.Contains(err.Error(), "ELF") {
		t.Fatalf("expected an ELF error, got %v", err)
	}
	if len(f.lxcCreates) != 0 || len(f.templates) != 0 || len(f.tokens) != 0 {
		t.Errorf("a refused binary must create nothing: creates=%d templates=%d tokens=%v", len(f.lxcCreates), len(f.templates), f.tokens)
	}
}

func TestProvisionCleanupSidecarStaticIP(t *testing.T) {
	f := newFake()
	p := sidecarProvider(t, f)
	st := sidecarState()
	st.Spec.Variables = map[string]string{
		VarGateway: "192.168.1.1", VarIPPrefix: "20",
		VarDNSServers: "[192.168.1.1]", VarNodeIPRanges: "[192.168.1.200-192.168.1.220]",
	}
	if err := p.ProvisionCleanupSidecar(t.Context(), st); err != nil {
		t.Fatal(err)
	}
	c := f.lxcCreates[0]
	if c["net0"] != "name=eth0,bridge=vmbr0,ip=192.168.1.221/20,gw=192.168.1.1" {
		t.Errorf("net0 not static: %q", c["net0"])
	}
	if c["nameserver"] != "192.168.1.1" {
		t.Errorf("nameserver not set: %q", c["nameserver"])
	}
	env := sidecarTemplate(t, f)[sidecarEnvPath]
	for _, want := range []string{envNetIP + "='192.168.1.221'", envNetPrefix + "='20'", envNetGW + "='192.168.1.1'", envNetDNS + "='192.168.1.1'"} {
		if !strings.Contains(env, want) {
			t.Errorf("env missing %q: %q", want, env)
		}
	}
}

// clusterVMs adds the VMs a running cluster "demo" would have: the bootstrap
// VM on pve1 and a CAPMOX-created control plane on pve2 with its disk on the
// shared nfs storage, plus a VM that carries the tag but is not the
// cluster's, and the bootstrap ISO on pve1/local.
func clusterVMs(f *fake) {
	f.vms = append(f.vms,
		vmRes{ID: "qemu/9100", Type: "qemu", VMID: 9100, Name: "demo-bootstrap", Node: "pve1", Status: "running", Tags: []string{"klotho-demo"}},
		vmRes{ID: "qemu/121", Type: "qemu", VMID: 121, Name: "demo-control-plane-x7k2p", Node: "pve2", Status: "running", Tags: []string{"klotho-demo"}},
		vmRes{ID: "qemu/122", Type: "qemu", VMID: 122, Name: "payroll-db", Node: "pve2", Status: "running", Tags: []string{"klotho-demo"}},
	)
	f.configs[9100] = map[string]any{"name": "demo-bootstrap", "scsi0": "local-lvm:vm-9100-disk-0,size=20G", "ide0": "local:iso/demo-bootstrap-cidata.iso,media=cdrom"}
	f.configs[121] = map[string]any{"name": "demo-control-plane-x7k2p", "scsi0": "nfs:vm-121-disk-0,size=20G"}
	f.configs[122] = map[string]any{"name": "payroll-db", "scsi0": "nfs:vm-122-disk-0,size=200G"}
	f.volumes["pve1/local"] = append(f.volumes["pve1/local"], volRes{VolID: "local:iso/demo-bootstrap-cidata.iso", Size: 400_000})
}

func TestLaunchDeletionSidecarScopesAndStarts(t *testing.T) {
	f := newFake()
	p := sidecarProvider(t, f)
	if err := p.ProvisionCleanupSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	clusterVMs(f)
	f.acls = nil

	if err := p.LaunchDeletionSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}

	tok := "root@pam!klotho-cleanup-demo"
	for _, want := range []string{
		"/vms/120 PVEVMAdmin " + tok,           // itself
		"/vms/9100 PVEVMAdmin " + tok,          // the bootstrap VM
		"/vms/121 PVEVMAdmin " + tok,           // the CAPMOX-created control plane
		"/storage/local-lvm PVEDatastoreAdmin " + tok,
		"/storage/nfs PVEDatastoreAdmin " + tok, // their disks
		"/storage/local PVEDatastoreAdmin " + tok, // the bootstrap ISO
		"/nodes/pve1 PVEAuditor " + tok,
		"/nodes/pve2 PVEAuditor " + tok,
	} {
		if !hasACL(f, want) {
			t.Errorf("missing grant %q in %v", want, f.acls)
		}
	}
	if hasACL(f, "/vms/122 PVEVMAdmin "+tok) {
		t.Errorf("the token was granted a VM that fails the ownership gate: %v", f.acls)
	}
	if exp := f.tokens["klotho-cleanup-demo"]; exp <= time.Now().Unix() || exp > time.Now().Add(2*DefaultSidecarTokenTTL).Unix() {
		t.Errorf("token lifetime not bounded at delete: expire=%d", exp)
	}
	if !hasOp(f.ops(), "lxc-start 120") {
		t.Errorf("sidecar not started: %v", f.ops())
	}
	if len(f.lxcCreates) != 1 {
		t.Errorf("delete must start the existing sidecar, not create another")
	}
}

func TestLaunchDeletionSidecarProvisionsWhenMissing(t *testing.T) {
	f := newFake()
	p := sidecarProvider(t, f)
	clusterVMs(f)

	if err := p.LaunchDeletionSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	if len(f.lxcCreates) != 1 {
		t.Fatalf("expected the sidecar to be provisioned on demand, got %d creates", len(f.lxcCreates))
	}
	// Scoped to the cluster's VMs before it is started, exactly like a
	// create-time sidecar.
	tok := "root@pam!klotho-cleanup-demo"
	if !hasACL(f, "/vms/9100 PVEVMAdmin "+tok) || !hasACL(f, "/vms/121 PVEVMAdmin "+tok) || !hasACL(f, "/storage/local PVEDatastoreAdmin "+tok) {
		t.Errorf("on-demand sidecar not scoped to the cluster before starting: %v", f.acls)
	}
	if !hasOp(f.ops(), "lxc-start 120") {
		t.Errorf("on-demand sidecar not started: %v", f.ops())
	}
	if f.find(120) == nil || f.find(120).Status != "running" {
		t.Errorf("on-demand sidecar should be running")
	}
}

func TestLaunchDeletionSidecarWithClusterTokenSkipsScoping(t *testing.T) {
	f := newFake()
	f.tokenCreateErr = errPermissionDenied
	p := sidecarProvider(t, f)
	if err := p.ProvisionCleanupSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	clusterVMs(f)
	if err := p.LaunchDeletionSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	if len(f.acls) != 0 {
		t.Errorf("no ACLs expected for a sidecar carrying the cluster token: %v", f.acls)
	}
	if !hasOp(f.ops(), "lxc-start 120") {
		t.Errorf("sidecar not started: %v", f.ops())
	}
}

func TestLaunchDeletionSidecarNeedsConnection(t *testing.T) {
	f := newFake()
	client := f.serve(t)
	p := New(client, Config{}) // no URL/token
	if err := p.LaunchDeletionSidecar(t.Context(), sidecarState()); err == nil {
		t.Fatal("expected an error without connection config")
	}
}

func TestTeardownSweepsSidecars(t *testing.T) {
	f := newFake()
	p := sidecarProvider(t, f)
	if err := p.ProvisionCleanupSidecar(t.Context(), sidecarState()); err != nil {
		t.Fatal(err)
	}
	// Never part of the plan...
	plan, err := p.Plan(t.Context(), sidecarState())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range plan.Resources {
		if r.Kind == ResourceKindSidecar || strings.HasSuffix(r.ID, "/120") {
			t.Errorf("sidecar listed in the plan: %+v", r)
		}
	}
	// ...but swept by Teardown.
	if err := p.Teardown(t.Context(), sidecarState(), plan); err != nil {
		t.Fatal(err)
	}
	if !hasOp(f.ops(), "delete-lxc 120 force=false") {
		t.Errorf("sidecar not removed by Teardown: %v", f.ops())
	}
	if f.find(120) != nil {
		t.Errorf("sidecar container still exists")
	}
}

func TestDeriveSidecarIP(t *testing.T) {
	cases := []struct {
		name, ranges string
		prefix       int
		endpoint, gw string
		want         string
	}{
		{"above pool top", "[192.168.1.200-192.168.1.220]", 20, "192.168.1.250", "192.168.1.1", "192.168.1.221"},
		{"skips endpoint", "[192.168.1.200-192.168.1.220]", 24, "192.168.1.221", "192.168.1.1", "192.168.1.222"},
		{"single address", "[10.0.0.5]", 24, "", "", "10.0.0.6"},
		{"bad prefix", "[192.168.1.200-192.168.1.220]", 0, "", "", ""},
		{"bad ranges", "[]", 24, "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := deriveSidecarIP(c.ranges, c.prefix, c.endpoint, c.gw); got != c.want {
				t.Fatalf("deriveSidecarIP(%q,%d) = %q, want %q", c.ranges, c.prefix, got, c.want)
			}
		})
	}
}

func TestSidecarNetwork(t *testing.T) {
	p := New(nil, Config{})
	staticVars := map[string]string{
		VarGateway: "192.168.1.1", VarIPPrefix: "20",
		VarDNSServers: "[192.168.1.1]", VarNodeIPRanges: "[192.168.1.200-192.168.1.220]",
		VarEndpointIP: "192.168.1.250",
	}
	// Derived from the cluster's network config.
	n := p.sidecarNetwork(&cluster.Spec{Variables: staticVars})
	if !n.static || n.ip != "192.168.1.221" || n.prefix != 20 || n.gateway != "192.168.1.1" || n.dns != "192.168.1.1" {
		t.Fatalf("derived net = %+v", n)
	}
	if got := n.net0("vmbr0"); got != "name=eth0,bridge=vmbr0,ip=192.168.1.221/20,gw=192.168.1.1" {
		t.Fatalf("net0 = %q", got)
	}
	// Explicit sidecar.ip wins, with a bare address taking the prefix from vars.
	p2 := New(nil, Config{Sidecar: SidecarConfig{IP: "192.168.1.9"}})
	n2 := p2.sidecarNetwork(&cluster.Spec{Variables: staticVars})
	if !n2.static || n2.ip != "192.168.1.9" || n2.prefix != 20 {
		t.Fatalf("explicit net = %+v", n2)
	}
	// No network config: DHCP fallback.
	n3 := p.sidecarNetwork(&cluster.Spec{Name: "x"})
	if n3.static {
		t.Fatalf("expected DHCP fallback, got %+v", n3)
	}
	if got := n3.net0("vmbr0"); got != "name=eth0,bridge=vmbr0,ip=dhcp" {
		t.Fatalf("dhcp net0 = %q", got)
	}
}
