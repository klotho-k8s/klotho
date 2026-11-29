package proxmox

import _ "embed"

// sidecarInitScript is the cleanup sidecar's init shim, baked into the
// throwaway Alpine LXC: it brings the network up and runs
// `klotho cleanup --from-payload`. See sidecar_init.sh and sidecar.go.
//
//go:embed sidecar_init.sh
var sidecarInitScript []byte
