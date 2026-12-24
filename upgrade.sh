#!/usr/bin/env bash
# upgrade.sh — Coefficient fork (3x-ui v3.13.0) one-line upgrade for an
# EXISTING panel. Preserves users/data: only the panel binary is replaced.
# /etc/x-ui is backed up cold (service stopped) and restored on rollback.
#
# Usage:
#   bash <(curl -Ls https://raw.githubusercontent.com/museovj28gjw/3x-ui/coefficient-v3.13.0/upgrade.sh)
#   bash upgrade.sh [tag]          # default tag: v3.13.0-coefficient.2
#
# Env overrides (mainly for testing):
#   XUI_BIN=/usr/local/x-ui/x-ui   XUI_ETC=/etc/x-ui   XUI_SERVICE=x-ui
#   XUI_ASSETS_BASE=<url>          XUI_UPGRADE_DRY_RUN=1 (download+verify only)
set -uo pipefail

TAG="${1:-v3.13.0-coefficient.2}"
XUI_BIN="${XUI_BIN:-/usr/local/x-ui/x-ui}"
XUI_ETC="${XUI_ETC:-/etc/x-ui}"
ASSETS_BASE="${XUI_ASSETS_BASE:-https://raw.githubusercontent.com/museovj28gjw/3x-ui/release-assets}"
DRY_RUN="${XUI_UPGRADE_DRY_RUN:-0}"
BACKUP_ROOT="${XUI_BACKUP_ROOT:-/root}"
STOPPED=0
DONE=0
BACKUP_DIR=""

say()  { echo "[upgrade] $*"; }
fail() { echo "[upgrade] ERROR: $*" >&2; exit 1; }

# --- architecture -----------------------------------------------------------
case "$(uname -m)" in
    x86_64 | x64 | amd64)        ARCH="amd64" ;;
    armv8* | arm64 | aarch64)    ARCH="arm64" ;;
    *) fail "Unsupported CPU architecture: $(uname -m) (only amd64/arm64 builds exist)" ;;
esac
ARCHIVE="x-ui-linux-${ARCH}.tar.gz"
BASE="${ASSETS_BASE}/${TAG}"

# --- existing install + service check ---------------------------------------
[[ -x "${XUI_BIN}" ]] || fail "Panel binary not found at ${XUI_BIN}. This script upgrades an existing panel; for a fresh server use install.sh."
[[ -d "${XUI_ETC}" ]] || fail "Panel config dir not found at ${XUI_ETC}. Aborting, nothing touched."
for tool in curl tar sha256sum; do
    command -v "${tool}" >/dev/null || fail "${tool} is required"
done
SVC="${XUI_SERVICE:-}"
if [[ "${DRY_RUN}" != "1" ]]; then
    [[ "$(id -u)" -eq 0 ]] || fail "Run as root (sudo)."
    command -v systemctl >/dev/null || fail "systemctl not found; use the manual method in README."
    if [[ -z "${SVC}" ]]; then
        for cand in x-ui 3x-ui; do
            if systemctl list-unit-files "${cand}.service" --no-legend 2>/dev/null | grep -q "^${cand}\.service"; then
                SVC="${cand}"; break
            fi
        done
    fi
    [[ -n "${SVC}" ]] || fail "No x-ui systemd unit found (set XUI_SERVICE). Panel untouched."
fi
say "Existing panel found: ${XUI_BIN} (arch ${ARCH}), upgrading to ${TAG}"

# --- counts (validated, read-only) ------------------------------------------
count_db() {
    local db="${XUI_ETC}/x-ui.db" out
    command -v sqlite3 >/dev/null && [[ -f "${db}" ]] || { echo "unavailable"; return; }
    out="$(sqlite3 -cmd ".timeout 5000" "file:${db}?mode=ro" \
        "SELECT 'clients=' || COUNT(*) FROM clients; SELECT 'inbounds=' || COUNT(*) FROM inbounds;" 2>/dev/null)" \
        || { echo "unavailable"; return; }
    out="$(echo "${out}" | tr '\n' ' ')"
    [[ "${out}" =~ ^clients=[0-9]+\ inbounds=[0-9]+\ $ ]] || { echo "unavailable"; return; }
    echo "${out}"
}

# --- rollback (atomic binary restore + cold DB restore) ---------------------
rollback() {
    trap - INT TERM HUP
    say "Rolling back ..."
    systemctl stop "${SVC}" >/dev/null 2>&1 || true
    if [[ -n "${BACKUP_DIR}" && -f "${BACKUP_DIR}/x-ui.old" ]]; then
        if cp -a "${BACKUP_DIR}/x-ui.old" "${XUI_BIN}.rollback" && chmod 755 "${XUI_BIN}.rollback" \
           && mv -f "${XUI_BIN}.rollback" "${XUI_BIN}"; then
            say "Previous binary restored."
        else
            echo "[upgrade] ERROR: could not restore binary; backup is at ${BACKUP_DIR}/x-ui.old" >&2
        fi
        if [[ -d "${BACKUP_DIR}/etc-x-ui" ]]; then
            cp -a "${BACKUP_DIR}/etc-x-ui/." "${XUI_ETC}/" \
                && say "Database/settings restored from backup." \
                || echo "[upgrade] ERROR: DB restore failed; backup is at ${BACKUP_DIR}/etc-x-ui" >&2
        fi
    fi
    systemctl start "${SVC}" || true
    fail "Upgrade failed and was rolled back. Backup kept at ${BACKUP_DIR}"
}
on_interrupt() {
    if [[ "${STOPPED}" -eq 1 && "${DONE}" -eq 0 ]]; then
        say "Interrupted during upgrade."
        rollback
    fi
    exit 130
}
trap on_interrupt INT TERM HUP

# --- download + verify (before stopping anything) ---------------------------
if [[ "${DRY_RUN}" == "1" ]]; then
    WORK="$(mktemp -d)" || fail "mktemp failed"
else
    WORK="$(mktemp -d "${BACKUP_ROOT}/xui-upgrade.XXXXXX")" || fail "mktemp failed in ${BACKUP_ROOT}"
fi
trap 'rm -rf "${WORK}"' EXIT
say "Downloading ${ARCHIVE} parts from ${BASE} ..."
curl -fsSLR --retry 5 --retry-delay 3 --connect-timeout 15 -o "${WORK}/parts.txt" "${BASE}/${ARCHIVE}.parts" \
    || fail "Cannot download parts manifest. Panel untouched."
: > "${WORK}/${ARCHIVE}"
while IFS= read -r part || [[ -n "${part}" ]]; do
    part="${part%$'\r'}"
    [[ -z "${part}" ]] && continue
    curl -fsSLR --retry 5 --retry-delay 3 --connect-timeout 15 --speed-limit 1 --speed-time 300 \
        -o "${WORK}/part.bin" "${BASE}/${part}" \
        || fail "Download of part ${part} failed. Panel untouched."
    cat "${WORK}/part.bin" >> "${WORK}/${ARCHIVE}" || fail "Assembling archive failed. Panel untouched."
    rm -f "${WORK}/part.bin"
done < "${WORK}/parts.txt"
[[ -s "${WORK}/${ARCHIVE}" ]] || fail "Downloaded archive is empty. Panel untouched."
curl -fsSLR --retry 5 --retry-delay 3 --connect-timeout 15 -o "${WORK}/${ARCHIVE}.sha256" "${BASE}/${ARCHIVE}.sha256" \
    || fail "Cannot download checksum. Panel untouched."
( cd "${WORK}" && sha256sum -c "${ARCHIVE}.sha256" >/dev/null ) \
    || fail "Checksum mismatch. Panel untouched."
say "Checksum OK."
tar -xzf "${WORK}/${ARCHIVE}" -C "${WORK}" x-ui/x-ui || fail "Extract failed. Panel untouched."
[[ -f "${WORK}/x-ui/x-ui" ]] || fail "Archive has no x-ui binary. Panel untouched."
chmod 755 "${WORK}/x-ui/x-ui"

if [[ "${DRY_RUN}" == "1" ]]; then
    say "Counts now: $(count_db)"
    say "Dry-run complete: download, checksum, extract OK. Nothing was stopped or replaced."
    DONE=1
    exit 0
fi

# --- stop, cold backup, counts ----------------------------------------------
STAMP="$(date +%F-%H%M%S)"
BACKUP_DIR="${BACKUP_ROOT}/x-ui-backup-${STAMP}"
say "Stopping ${SVC} service ..."
systemctl stop "${SVC}" || fail "Could not stop ${SVC}. Panel untouched."
STOPPED=1
mkdir -p "${BACKUP_DIR}" || rollback
cp -a "${XUI_ETC}" "${BACKUP_DIR}/etc-x-ui" || rollback
cp -a "${XUI_BIN}" "${BACKUP_DIR}/x-ui.old" || rollback
say "Backup saved: ${BACKUP_DIR}"
COUNTS_BEFORE="$(count_db)"
say "Before: ${COUNTS_BEFORE}"

# --- replace binary only ------------------------------------------------------
cp "${WORK}/x-ui/x-ui" "${XUI_BIN}.new" || rollback
chmod 755 "${XUI_BIN}.new" || rollback
mv -f "${XUI_BIN}.new" "${XUI_BIN}" || rollback
say "Starting ${SVC} service ..."
systemctl start "${SVC}" || rollback

ACTIVE=0
for _ in $(seq 1 30); do
    if systemctl is-active --quiet "${SVC}"; then ACTIVE=1; break; fi
    sleep 1
done
[[ "${ACTIVE}" -eq 1 ]] || rollback

COUNTS_AFTER="$(count_db)"
say "After:  ${COUNTS_AFTER}"
if [[ "${COUNTS_BEFORE}" != "unavailable" && "${COUNTS_AFTER}" != "unavailable" \
      && "${COUNTS_AFTER}" != "${COUNTS_BEFORE}" ]]; then
    rollback
fi
[[ "${COUNTS_BEFORE}" == "unavailable" || "${COUNTS_AFTER}" == "unavailable" ]] \
    && say "Warning: counts unavailable, count verification skipped."

DONE=1
say "Done. Panel upgraded to ${TAG}; users, inbounds, links and settings preserved."
say "Version: $("${XUI_BIN}" -v 2>/dev/null || echo unknown)"
say "Backup kept at ${BACKUP_DIR} (delete it yourself when sure)."
