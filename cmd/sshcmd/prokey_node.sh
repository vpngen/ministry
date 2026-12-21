#!/bin/sh
# Forced command for a keydesk node's SSH key on the ministry host. One line
# per node in the account's authorized_keys:
#
#   restrict,command="/opt/vg-head-vpnapi/prokey_node.sh <realm_id>" ssh-ed25519 AAAA... node-<name>
#
# The realm comes from that line, never from the client. The client's command
# line (SSH_ORIGINAL_COMMAND) is ignored on purpose: the request is JSON on
# stdin ({"brigade_id" (the real one),"kind","request_id"}) and prokey -node parses it, so
# nothing a node sends is ever interpreted by a shell. Env as ssh_command.sh
# gives prokey: OBFS_UUID from ckvip.env, the partner knobs from ckpro.env.
# Contract: embassy-tgbot/context/PRO_STATE_TRIAL.md 10.
set -eu

realm="${1:-}"
if [ -z "${realm}" ]; then
    printf '%s\n' '{"code":500,"status":"error","message":"prokey_node.sh: realm id missing in the forced command"}'
    exit 1
fi

if [ -s /etc/vgdept/ckvip.env ]; then
    # shellcheck disable=SC1091
    . /etc/vgdept/ckvip.env
fi

if [ -s /etc/vgdept/ckpro.env ]; then
    set -a
    # shellcheck disable=SC1091
    . /etc/vgdept/ckpro.env
    set +a
fi

basedir=$(dirname "$0")

OBFS_UUID="${OBFS_UUID:-}" exec "${basedir}/prokey" -node -realm "${realm}" -j
