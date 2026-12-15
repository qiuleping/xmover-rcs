#!/usr/bin/env bash
set -euo pipefail

if [[ "${EUID}" -ne 0 ]]; then
    echo "Run the VIP service as root." >&2
    exit 1
fi

operation=${1:-}
: "${RCS_VIP_IFACE:?missing RCS_VIP_IFACE}"
: "${RCS_VIP_CIDR:?missing RCS_VIP_CIDR}"
vip_address=${RCS_VIP_CIDR%/*}
address_list=$(ip -o -4 address show dev "$RCS_VIP_IFACE")
current_cidrs=$(awk '{print $4}' <<<"$address_list")

vip_is_local() {
    grep -Fxq -- "$RCS_VIP_CIDR" <<<"$current_cidrs"
}

case "$operation" in
    up)
        # Authorization is written by the operator after recording peer isolation.
        # The boot ID scopes that authorization to this host's current boot.
        approval=/run/rcs-ha/ingress.approved
        if [[ ! -f "$approval" || -L "$approval" ]] ||
            [[ "$(stat -c '%u:%a' "$approval")" != "0:600" ]] ||
            ! cmp -s /proc/sys/kernel/random/boot_id "$approval"; then
            echo "No valid ingress approval for the current boot." >&2
            exit 1
        fi

        role=$(docker compose --env-file /etc/rcs-ha/node.env \
            -f /opt/rcs-ha/compose.yaml exec -T --user postgres pg \
            psql -X -Aqt -v ON_ERROR_STOP=1 -U postgres -d postgres \
            -c "SELECT NOT pg_is_in_recovery() AND current_setting('transaction_read_only') = 'off';")
        if [[ "$role" != "t" ]]; then
            echo "The local PostgreSQL node is not writable." >&2
            exit 1
        fi

        if ! vip_is_local; then
            arping -D -q -c 2 -w 4 -I "$RCS_VIP_IFACE" "$vip_address"
            ip -4 address add "$RCS_VIP_CIDR" dev "$RCS_VIP_IFACE"
            if ! arping -U -q -c 3 -w 4 -I "$RCS_VIP_IFACE" "$vip_address"; then
                ip -4 address del "$RCS_VIP_CIDR" dev "$RCS_VIP_IFACE"
                exit 1
            fi
        fi
        ;;
    down)
        if vip_is_local; then
            ip -4 address del "$RCS_VIP_CIDR" dev "$RCS_VIP_IFACE"
        fi
        ;;
    *)
        echo "Usage: $0 up|down" >&2
        exit 2
        ;;
esac
