#!/bin/sh
# klotho cleanup sidecar: init shim.
#
# Baked into a throwaway Alpine LXC and run once at boot by the container's
# init. It only brings the network up and hands over to the klotho binary;
# every teardown decision lives in `klotho cleanup` (provider/infrastructure/
# proxmox/cleanup.go), the same code path a host runs. The finisher deletes
# this container as its last act, so the power-off below is a fallback for
# the case where that request never lands.
set -u

export PATH=/usr/local/bin:/usr/sbin:/sbin:/usr/bin:/bin
log() { echo "[klotho-cleanup] $*"; }

ENV_FILE=/etc/klotho/cleanup.env
if [ -r "$ENV_FILE" ]; then
	. "$ENV_FILE"
else
	log "missing $ENV_FILE; giving up"
	sleep 30
	poweroff -f 2>/dev/null || halt -f 2>/dev/null || true
	exit 1
fi

# Bring eth0 up. The address is baked (KLOTHO_NET_*) when the environment has
# no DHCP; the custom rootfs is not one Proxmox configures, so configure the
# interface here. Fall back to a DHCP lease when no static address was baked.
if [ -n "${KLOTHO_NET_IP:-}" ]; then
	: "${KLOTHO_NET_PREFIX:=24}"
	log "configuring eth0 ${KLOTHO_NET_IP}/${KLOTHO_NET_PREFIX} gw ${KLOTHO_NET_GW:-none} dns ${KLOTHO_NET_DNS:-none}"
	ip link set eth0 up 2>/dev/null
	ip addr add "${KLOTHO_NET_IP}/${KLOTHO_NET_PREFIX}" dev eth0 2>/dev/null
	[ -n "${KLOTHO_NET_GW:-}" ] && ip route add default via "$KLOTHO_NET_GW" 2>/dev/null
	[ -n "${KLOTHO_NET_DNS:-}" ] && printf 'nameserver %s\n' "$KLOTHO_NET_DNS" > /etc/resolv.conf
else
	log "no static address baked; bringing eth0 up with DHCP"
	ip link set eth0 up 2>/dev/null
	udhcpc -i eth0 -n -q >/dev/null 2>&1 || true
fi

# --watch: wait until the cluster's API has stayed gone for the payload's
# grace window (Cluster API has then done what it can) before sweeping; the
# timeout bounds a delete that never completes. --yes: no human here.
PAYLOAD=${KLOTHO_PAYLOAD:-/etc/klotho/cleanup.json}
log "running: klotho cleanup --from-payload $PAYLOAD --watch --watch-timeout 1h --yes"
/usr/local/bin/klotho cleanup --from-payload "$PAYLOAD" --watch --watch-timeout 1h --yes
rc=$?
log "klotho cleanup exited with status $rc"

# A successful run never reaches here: deleting this container kills the
# shell. If it did, the self-delete did not land; stop looping init so the
# container at least sits stopped (tagged klotho-sidecar) for Teardown to find.
sleep 30
poweroff -f 2>/dev/null || halt -f 2>/dev/null || true
