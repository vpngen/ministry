#!/bin/sh

# interpret first argument as command
# pass rest args to scripts

printdef() {
    echo "Usage: <command> <args...>"
    exit 1
}

if [ $# -eq 0 ]; then
    if [ -z "${SSH_ORIGINAL_COMMAND}" ]; then
        printdef
    fi
    eval set -- "${SSH_ORIGINAL_COMMAND}"
fi

EnvironmentFile=/etc/vgdept/ckvip.env
if [ -s "${EnvironmentFile}" ]; then
    # shellcheck disable=SC1090
    . "${EnvironmentFile}"
fi

cmd=${1}; shift
basedir=$(dirname "$0")

if [ "createbrigade" = "${cmd}" ]; then
    FREE_REGS_CLOSED="${FREE_REGS_CLOSED}" FREE_REGS_OPEN_LABELS="${FREE_REGS_OPEN_LABELS}" "${basedir}"/createbrigade "$@"
elif [ "restorebrigadier" = "${cmd}" ]; then
    "${basedir}"/restorebrigadier "$@"
elif [ "protrial" = "${cmd}" ]; then
    OBFS_UUID="${OBFS_UUID}" PRO_TRIAL_DAYS="${PRO_TRIAL_DAYS}" PRO_TRIALS_CLOSED="${PRO_TRIALS_CLOSED}" "${basedir}"/protrial "$@"
elif [ "procreate" = "${cmd}" ]; then
    # a brand-new PRO brigade for the chat (bot: «Хочу новую PRO-бригаду»); PRO_NEW_FLOOR / PRO_NEW_BRIGADES_CLOSED / PRO_REALM_ID are optional
    OBFS_UUID="${OBFS_UUID}" PRO_TRIAL_DAYS="${PRO_TRIAL_DAYS}" PRO_TRIALS_CLOSED="${PRO_TRIALS_CLOSED}" \
    PRO_NEW_BRIGADES_CLOSED="${PRO_NEW_BRIGADES_CLOSED}" PRO_NEW_FLOOR="${PRO_NEW_FLOOR}" PRO_REALM_ID="${PRO_REALM_ID}" \
    "${basedir}"/procreate "$@"
elif [ "prokey" = "${cmd}" ]; then
    # PRO socket keys for the bot; the partner knobs (PRO_PRODUCT_*, PRO_ADMIN_TOKEN) live in ckpro.env
    if [ -s /etc/vgdept/ckpro.env ]; then
        set -a
        # shellcheck disable=SC1091
        . /etc/vgdept/ckpro.env
        set +a
    fi
    OBFS_UUID="${OBFS_UUID}" "${basedir}"/prokey "$@"
elif [ "checkbrigadier" = "${cmd}" ]; then
    OBFS_UUID="${OBFS_UUID}" "${basedir}"/checkbrigadier "$@"
elif [ "synclabels" = "${cmd}" ]; then
    "${basedir}"/synclabels "$@"
elif [ "readmsgs" = "${cmd}" ]; then
    OBFS_UUID="${OBFS_UUID}" "${basedir}"/readmsgs "$@"
elif [ "readpush" = "${cmd}" ]; then
    OBFS_UUID="${OBFS_UUID}" "${basedir}"/readpush "$@"
elif [ "readpushvip" = "${cmd}" ]; then
    OBFS_UUID="${OBFS_UUID}" "${basedir}"/readpushvip "$@"
elif [ "reqvipid" = "${cmd}" ]; then
    OBFS_UUID="${OBFS_UUID}" MOCK="${MOCK}" "${basedir}"/reqvipid "$@"
elif [ "reservebrigade" = "${cmd}" ]; then
    # the billing-user lookup (billinguser) needs the partner knobs of ckpro.env (PRO_ADMIN_TOKEN, PRO_ADMIN_URL)
    if [ -s /etc/vgdept/ckpro.env ]; then
        set -a
        # shellcheck disable=SC1091
        . /etc/vgdept/ckpro.env
        set +a
    fi
    OBFS_UUID="${OBFS_UUID}" VIP_ENDPOINT="${VIP_ENDPOINT}" "${basedir}"/reservebrigade "$@"
else
    echo "Unknown command: ${cmd}"
    printdef
fi
