package proxmox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

// Environment variables the init shim reads from sidecarEnvPath for the
// static network the shim brings eth0 up with. Unset means the shim falls
// back to requesting a DHCP lease. The Proxmox connection travels in the same
// file under klotho's own configuration variables (KLOTHO_PROXMOX_*).
const (
	envNetIP     = "KLOTHO_NET_IP"
	envNetPrefix = "KLOTHO_NET_PREFIX"
	envNetGW     = "KLOTHO_NET_GW"
	envNetDNS    = "KLOTHO_NET_DNS"
)

// rootfsFile is one file baked into the sidecar's rootfs.
type rootfsFile struct {
	path string // tar entry name, no leading slash
	mode int64
	data []byte
}

// renderEnvFile renders env as shell-sourceable "export KEY='value'" lines in
// a stable order. Single quotes in values are escaped so the file is safe to
// source.
func renderEnvFile(env map[string]string) []byte {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString("export ")
		b.WriteString(k)
		b.WriteString("='")
		b.WriteString(strings.ReplaceAll(env[k], "'", `'\''`))
		b.WriteString("'\n")
	}
	return []byte(b.String())
}

// buildSidecarTemplate builds the one-shot Alpine LXC template: the base
// minirootfs with files baked in and the container's init wired to run the
// shim (and so `klotho cleanup`) once at boot. The result is a
// gzip-compressed tar ready to upload as a vztmpl.
func (p *Provider) buildSidecarTemplate(ctx context.Context, files []rootfsFile) ([]byte, error) {
	base, err := p.alpineRootfs(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = base.Close() }()
	return injectFiles(base, files)
}

// alpineRootfs returns the base minirootfs reader, from the injected source in
// tests or by fetching (and optionally verifying) the configured tarball.
func (p *Provider) alpineRootfs(ctx context.Context) (io.ReadCloser, error) {
	if p.rootfsSource != nil {
		return p.rootfsSource(ctx)
	}
	url := firstNonEmpty(p.cfg.Sidecar.AlpineRootfsURL, DefaultAlpineRootfsURL)
	sum := firstNonEmpty(p.cfg.Sidecar.AlpineRootfsSHA256, DefaultAlpineRootfsSHA256)
	body, err := sidecarHTTPGet(ctx, url)
	if err != nil {
		return nil, err
	}
	if sum == "" {
		return body, nil
	}
	// Verify: the digest matters, so the whole tarball is buffered and checked
	// before it is used.
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	got := sha256.Sum256(data)
	if hex.EncodeToString(got[:]) != strings.ToLower(sum) {
		return nil, fmt.Errorf("proxmox: Alpine rootfs %s failed digest check", url)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// inittabRunOnce is appended to the container's /etc/inittab so BusyBox init
// runs the shim exactly once at boot, logging to a file in the container.
const inittabRunOnce = "::once:/" + sidecarInitPath + " > /var/log/klotho-cleanup.log 2>&1\n"

// injectFiles reads a gzip-compressed tar (the base rootfs) and returns a new
// gzip-compressed tar with files added (and their parent directories ensured)
// and the init wired to run the shim once at boot. The whole archive is held
// in memory; the Alpine minirootfs is a few megabytes and the klotho binary a
// few tens.
func injectFiles(base io.Reader, files []rootfsFile) ([]byte, error) {
	gzr, err := gzip.NewReader(base)
	if err != nil {
		return nil, fmt.Errorf("reading rootfs gzip: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	type entry struct {
		hdr  *tar.Header
		data []byte
	}
	var entries []entry
	inittabIdx := -1
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading rootfs tar: %w", err)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		var data []byte
		if hdr.Typeflag == tar.TypeReg {
			if data, err = io.ReadAll(tr); err != nil {
				return nil, fmt.Errorf("reading %s from rootfs: %w", hdr.Name, err)
			}
		}
		hdr.Name = name
		entries = append(entries, entry{hdr: hdr, data: data})
		if name == "etc/inittab" {
			inittabIdx = len(entries) - 1
		}
	}

	// Wire the container's init to run the shim once at boot. Done by index,
	// not a retained pointer, so later appends that reallocate entries do not
	// leave us editing a stale backing array.
	if inittabIdx >= 0 {
		data := append(bytes.TrimRight(entries[inittabIdx].data, "\n"), append([]byte("\n"), inittabRunOnce...)...)
		entries[inittabIdx].data = data
		entries[inittabIdx].hdr.Size = int64(len(data))
	} else {
		// No inittab in the base: supply a minimal BusyBox-init one that runs
		// the shim and keeps the container alive long enough to finish.
		data := []byte("::sysinit:/sbin/openrc sysinit\n" + inittabRunOnce)
		entries = append(entries, entry{hdr: &tar.Header{Name: "etc/inittab", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))}, data: data})
	}

	// Our baked files, each with its parent directories, written last so they
	// override anything in the base.
	for _, f := range files {
		for _, dir := range parentDirs(f.path) {
			entries = append(entries, entry{hdr: &tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755}})
		}
		entries = append(entries, entry{hdr: &tar.Header{Name: f.path, Typeflag: tar.TypeReg, Mode: f.mode, Size: int64(len(f.data))}, data: f.data})
	}

	// Collapse duplicate paths, last writer winning: our baked dirs may
	// already exist in the base, which names them with a trailing slash
	// ("usr/local/"). GNU tar tolerates duplicates, but a strict unpacker
	// treats "usr/local/" and "usr/local" as the same path and rejects the
	// archive, so emit each path once (keyed without the trailing slash),
	// keeping first-seen order.
	idx := make(map[string]int, len(entries))
	deduped := entries[:0]
	for _, e := range entries {
		key := strings.TrimSuffix(e.hdr.Name, "/")
		if i, ok := idx[key]; ok {
			deduped[i] = e
			continue
		}
		idx[key] = len(deduped)
		deduped = append(deduped, e)
	}
	entries = deduped

	var out bytes.Buffer
	gzw := gzip.NewWriter(&out)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		if e.hdr.Typeflag == tar.TypeReg {
			e.hdr.Size = int64(len(e.data))
		}
		if err := tw.WriteHeader(e.hdr); err != nil {
			return nil, fmt.Errorf("writing %s header: %w", e.hdr.Name, err)
		}
		if len(e.data) > 0 {
			if _, err := tw.Write(e.data); err != nil {
				return nil, fmt.Errorf("writing %s: %w", e.hdr.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gzw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// parentDirs lists the directories above a tar entry, outermost first
// ("etc/klotho/x" -> ["etc", "etc/klotho"]).
func parentDirs(p string) []string {
	var dirs []string
	for d := path.Dir(p); d != "." && d != "/" && d != ""; d = path.Dir(d) {
		dirs = append([]string{d}, dirs...)
	}
	return dirs
}
