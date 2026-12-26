#!/bin/sh
# SPDX-License-Identifier: MIT
# Native packages only. Never changes firmware, firewall or other proxy services.
# The rollback downloader intentionally changes these globals in a subshell.
# shellcheck disable=SC2030,SC2031
set -eu
umask 077

REPOSITORY=slobys/NaiLink
release=openwrt-v0.6.98
asset_dir=''
local_cores=0
local_core_archive=''
mode=install
action=install
stage=''
stage_parent=/tmp
custom_stage=0
backup=''
backup_dir=/root/daed-backups
backup_tmp=''
rules_digest=''
rules_archive=''
stopped=0
menu=auto
explicit_action=0
explicit_release=0
latest_install=0
latest_release=0
update_only=0
first_core=''
first_core_mode=tproxy
resume_first_core=0
first_core_marker=/etc/daed/.pending-first-core
recoverable=0
packages_changed=0
rollback_ready=0
backup_verified=0
was_running=0
was_autostart=0
prepare_deadline=''
prepare_timeout=900

fail() { printf 'NaiLink: %s\n' "$*" >&2; exit 1; }
usage() {
	cat <<'EOF'
Usage: sh install.sh [--install | --uninstall | --reinstall] [--latest | --release TAG] [--asset-dir DIRECTORY] [--check | --dry-run]
  --menu        Open the Chinese install/update, uninstall and check menu.
  --install     Install or upgrade this script's release without the menu.
  --latest      Resolve and verify the newest published OpenWrt release, including pre-releases.
  --update-only Require an existing managed install; never install fresh.
  --core NAME   First install with sing-box or mihomo. Use --check to preview.
  --prepare-timeout SECONDS  Upgrade preparation budget, from 1 to 900 seconds.
  --uninstall   Back up data, remove NaiLink packages and clear its config/data.
  --reinstall   Verify new assets, then back up/uninstall and install fresh.
  --check       Read-only compatibility check; no package/repository changes.
  --dry-run     Verify assets; APK also simulates dependencies using cached feeds.
  --asset-dir   Use downloaded release assets (dependencies still use firmware feeds).
                For upgrades place the installed release assets in DIRECTORY/rollback.
  --local-cores Use only bundled optional-core archives. Requires --asset-dir.
  --staging-dir DIRECTORY  Stage downloads on an existing writable filesystem.
With no action flag, a terminal opens the menu; non-interactive callers retain
the direct install behavior. Menu install/update fetches the latest installer
unless --release or --asset-dir is supplied. Uninstall works offline.
EOF
}
show_menu() {
	current='未安装或版本未知'
	if [ -r /usr/share/daed-router/version ]; then
		IFS= read -r current </usr/share/daed-router/version || :
		case "$current" in ''|*[!a-zA-Z0-9._+-]*) current='版本未知' ;; esac
	fi
	while :; do
		printf '\nNaiLink · 奶油互联\n当前版本：%s\n' "$current"
		if [ "$explicit_release" = 1 ] || [ -n "$asset_dir" ]; then
			printf '目标版本：%s\n' "${release#openwrt-v}"
		else
			printf '安装/更新时联网获取最新发布版；卸载可离线执行。\n'
		fi
		printf '\n  1) 安装 / 更新（保留节点和配置）\n  2) 卸载（先备份，再清理插件和配置）\n  3) 检查环境（不修改系统）\n  4) 首次安装 · sing-box\n  5) 首次安装 · mihomo\n  0) 退出\n\n请选择 [0-5]：'
		if ! IFS= read -r choice; then printf '\n已退出，未执行操作。\n'; exit 0; fi
		case "$choice" in
		1|4|5)
			action=install; mode=install
			case "$choice" in 4) first_core=sing-box ;; 5) first_core=mihomo ;; esac
			if [ "$explicit_release" = 0 ] && [ -z "$asset_dir" ]; then latest_install=1; fi
			return ;;
		2)
			printf '\n卸载将停止服务，备份到 /root/daed-backups，再删除插件、节点和配置。\n已有备份和共享依赖将保留。确认卸载？[y/N]：'
			confirm=''
			IFS= read -r confirm || :
			case "$confirm" in y|Y|yes|YES) action=uninstall; mode=install; return ;;
			*) printf '已取消卸载。\n' ;; esac ;;
		3) action=install; mode=check; return ;;
		0|'') printf '已退出，未执行操作。\n'; exit 0 ;;
		*) printf '输入无效，请选择 0 到 5。\n' ;;
		esac
	done
}
download_clock() {
	# Linux uptime is monotonic even while NTP corrects the wall clock.
	if [ -r /proc/uptime ]; then
		IFS= read -r dl_uptime < /proc/uptime
		printf '%s\n' "${dl_uptime%%.*}"
	else
		date +%s
	fi
}
wait_management_http() {
	# Restoring a large native profile can take the whole bounded core startup
	# budget before management HTTP opens. Share one monotonic deadline across
	# retries; neither HTTP timeouts nor clock corrections reset that budget.
	wm_address=$1
	wm_deadline=$(($(download_clock) + 120))
	wm_attempts=0
	while [ "$wm_attempts" -lt 120 ] && [ "$(download_clock)" -lt "$wm_deadline" ]; do
		if pidof daed >/dev/null 2>&1 && uclient-fetch -T 2 -O /dev/null "http://$wm_address/" >/dev/null 2>&1; then return 0; fi
		wm_attempts=$((wm_attempts + 1))
		sleep 1
	done
	return 1
}
download_remaining() {
	dl_remaining=$((dl_deadline - $(download_clock)))
	[ "$dl_remaining" -le "$dl_timeout" ] || dl_remaining=$dl_timeout
	[ "$dl_remaining" -gt 0 ] || { dl_error=download_timeout; return 1; }
}
download_https() {
	dl_output=$1; dl_url=$2; dl_timeout=$3; dl_accept=${4:-}
	# The whole file shares a deadline, including client/family/origin fallback.
	# Giving each retry a fresh ten minutes can outlive the maintenance worker.
	dl_deadline=${5:-$(($(download_clock) + dl_timeout))}
	dl_error=download_failed
	case "$dl_url" in https://*) ;; *) return 1 ;; esac
	# Some firmware curl builds/resolvers fail while uclient-fetch still works.
	# Never keep a partial response or disable HTTPS certificate verification.
	if command -v curl >/dev/null 2>&1; then
		set -- --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --tlsv1.2 \
			--connect-timeout 10 --user-agent 'NaiLink-installer'
		[ -z "$dl_accept" ] || set -- "$@" --header "$dl_accept"
		dl_exit=0
		download_remaining || return 1
		curl "$@" --max-time "$dl_remaining" --output "$dl_output" "$dl_url" || dl_exit=$?
		if [ "$dl_exit" = 0 ] && [ -s "$dl_output" ]; then return 0; fi
		rm -f "$dl_output"
		case "$dl_exit" in
			6) dl_error=download_dns ;;
			28) dl_error=download_timeout ;;
			35|51|58|60|77|83|90|91) dl_error=download_tls ;;
			7|18|52|55|56) dl_error=download_connection ;;
			22) dl_error=download_http ;;
		esac
		case "$dl_exit" in 6|7|18|28|35|52|55|56)
			download_remaining || return 1
			if curl -4 "$@" --max-time "$dl_remaining" --output "$dl_output" "$dl_url" && [ -s "$dl_output" ]; then return 0; fi
			rm -f "$dl_output" ;;
		esac
	fi
	if command -v uclient-fetch >/dev/null 2>&1; then
		set -- -U 'NaiLink-installer'
		[ -z "$dl_accept" ] || set -- "$@" "--header=$dl_accept"
		download_remaining || return 1
		if uclient-fetch "$@" -T "$dl_remaining" -O "$dl_output" "$dl_url" && [ -s "$dl_output" ]; then return 0; fi
		rm -f "$dl_output"
		download_remaining || return 1
		if uclient-fetch -4 "$@" -T "$dl_remaining" -O "$dl_output" "$dl_url" && [ -s "$dl_output" ]; then return 0; fi
		rm -f "$dl_output"
	fi
	return 1
}

# Alternate GitHub-owned asset route; keep the exact release, checksums and
# certificate verification. Cache only private metadata for this transaction.
download_api_asset() {
	command -v jsonfilter >/dev/null 2>&1 || return 1
	ra_metadata="$stage/.github-$release.json"
	if [ ! -s "$ra_metadata" ]; then
		if ! download_https "$ra_metadata" "https://api.github.com/repos/$REPOSITORY/releases/tags/$release" 60 'Accept: application/vnd.github+json' "$ra_deadline"; then return 1; fi
	fi
	if [ "$(jsonfilter -i "$ra_metadata" -e '@.tag_name' 2>/dev/null)" != "$release" ] || \
		[ "$(jsonfilter -i "$ra_metadata" -e '@.draft' 2>/dev/null)" != false ]; then
		dl_error=download_invalid; return 1
	fi
	ra_id=$(jsonfilter -i "$ra_metadata" -e "@.assets[@.name=\"$ra_name\"].id" 2>/dev/null) || ra_id=''
	case "$ra_id" in ''|0|*[!0-9]*) dl_error=download_asset_missing; return 1 ;; esac
	[ "${#ra_id}" -le 19 ] || { dl_error=download_invalid; return 1; }
	[ "$(jsonfilter -i "$ra_metadata" -e "@.assets[@.name=\"$ra_name\"].state" 2>/dev/null)" = uploaded ] || { dl_error=download_invalid; return 1; }
	download_https "$ra_output" "https://api.github.com/repos/$REPOSITORY/releases/assets/$ra_id" "$ra_timeout" 'Accept: application/octet-stream' "$ra_deadline"
}
download_release_asset() {
	ra_name=$1; ra_output=$2; ra_timeout=$3
	ra_deadline=$(($(download_clock) + ra_timeout))
	if [ -n "$prepare_deadline" ] && [ "$prepare_deadline" -lt "$ra_deadline" ]; then ra_deadline=$prepare_deadline; fi
	# Once the official API works, avoid re-probing a broken website for every
	# package. A failed preferred route still falls back to the other origin.
	if [ "${prefer_asset_api:-0}" = 1 ]; then
		if download_api_asset; then return 0; fi
	else
		if download_https "$ra_output" "https://github.com/$REPOSITORY/releases/download/$release/$ra_name" "$ra_timeout" '' "$ra_deadline"; then return 0; fi
		if download_api_asset; then prefer_asset_api=1; return 0; fi
		return 1
	fi
	download_https "$ra_output" "https://github.com/$REPOSITORY/releases/download/$release/$ra_name" "$ra_timeout" '' "$ra_deadline"
}
version_at_least() {
	awk -v target="$1" -v minimum="$2" 'BEGIN {
		if (minimum !~ /^[0-9]+\.[0-9]+\.[0-9]+$/) exit 0;
		split(target, newer, "."); split(minimum, older, ".");
		for (i=1; i<=3; i++) {
			if (newer[i]+0 > older[i]+0) exit 0;
			if (newer[i]+0 < older[i]+0) exit 1;
		}
	}'
}
installer_version() {
	awk '/^release=openwrt-v[0-9]+\.[0-9]+\.[0-9]+$/ {sub(/^release=openwrt-v/, ""); print; count++} END {if(count!=1) exit 1}' "$1"
}
install_latest_release() {
	for tool in sha256sum awk mktemp; do
		command -v "$tool" >/dev/null 2>&1 || fail "Missing tool: $tool"
	done
	stage=$(mktemp -d "$stage_parent/daed-install.XXXXXX") || fail 'Cannot create staging directory.'
	printf '\n正在查找最新发布的 NaiLink OpenWrt 版本…\n'
	# The public feed includes pre-releases and excludes drafts. Extract only
	# canonical release links; never interpret release descriptions as tags.
	if download_https "$stage/releases" "https://github.com/$REPOSITORY/releases.atom" 30; then
		awk -F '"' -v prefix="https://github.com/$REPOSITORY/releases/tag/" '
			/^[[:space:]]*<link rel="alternate" type="text\/html" href=/ && index($6, prefix)==1 {
				print substr($6, length(prefix)+1)
			}
		' "$stage/releases" > "$stage/tags"
	else
		: > "$stage/tags"
	fi
	if ! grep -Eq '^openwrt-v[0-9]+\.[0-9]+\.[0-9]+$' "$stage/tags" && command -v jsonfilter >/dev/null 2>&1; then
		if download_https "$stage/releases" "https://api.github.com/repos/$REPOSITORY/releases?per_page=30" 30 'Accept: application/vnd.github+json'; then
			jsonfilter -i "$stage/releases" -e '@[@.draft=false].tag_name' > "$stage/tags" || :
		fi
	fi
	# Numeric comparison keeps 0.6.100 ahead of 0.6.99, even when a release
	# was published out of order.
	release=$(awk '
		/^openwrt-v[0-9]+\.[0-9]+\.[0-9]+$/ {
			split(substr($0, 10), candidate, ".")
			for (i=1; i<=3; i++) {
				if (candidate[i]+0 < best[i]+0) break
				if (candidate[i]+0 > best[i]+0 || best_tag=="") {
					best_tag=$0
					split(substr(best_tag, 10), best, ".")
					break
				}
			}
		}
		END {if (best_tag=="") exit 1; print best_tag}
	' "$stage/tags") || fail '无法确认最新发布版。请检查路由器能否通过 HTTPS 访问 github.com 或 api.github.com。'
	printf '找到发布版 %s，正在校验安装脚本…\n' "${release#openwrt-v}"
	if ! download_release_asset SHA256SUMS "$stage/SHA256SUMS" 60 || ! download_release_asset install.sh "$stage/install.sh" 60; then
		fail "无法获取 $release 的安装脚本或校验清单。"
	fi
	checksum=$(awk '$2=="install.sh" || $2=="*install.sh" {count++; if (length($1)==64 && $1 ~ /^[0-9a-fA-F]+$/) print tolower($1)} END {if (count!=1) exit 1}' "$stage/SHA256SUMS") || checksum=''
	if [ -z "$checksum" ] || ! printf '%s  %s\n' "$checksum" "$stage/install.sh" | sha256sum -c - >/dev/null || ! sh -n "$stage/install.sh"; then
		fail "发布版 $release 的安装脚本校验失败。"
	fi
	if ! target=$(installer_version "$stage/install.sh") || [ "$target" != "${release#openwrt-v}" ]; then
		fail "安装脚本的版本与 $release 不一致。"
	fi
	if [ "$mode" = install ] && [ -r /usr/share/daed-router/version ]; then
		IFS= read -r installed_version </usr/share/daed-router/version || :
		if ! version_at_least "$target" "${installed_version%%-*}"; then
			fail '发布版低于已安装版本，已取消安装。'
		fi
	fi
	set -- "--$mode" --release "$release"
	[ -z "$first_core" ] || set -- "$@" --core "$first_core"
	[ "$custom_stage" = 0 ] || set -- "$@" --staging-dir "$stage_parent"
	sh "$stage/install.sh" "$@"
}
install_latest() {
	stage=$(mktemp -d "$stage_parent/daed-install.XXXXXX") || fail 'Cannot create staging directory.'
	url="https://raw.githubusercontent.com/$REPOSITORY/main/openwrt/install.sh"
	printf '\n正在获取最新安装脚本，现有服务和数据尚未改动…\n'
	if ! command -v curl >/dev/null 2>&1 && ! command -v uclient-fetch >/dev/null 2>&1; then
		fail 'Requires curl or uclient-fetch with working HTTPS certificate verification.'
	fi
	if ! download_https "$stage/install.sh" "$url" 60; then
		printf '主下载入口不可用，正在尝试 GitHub 官方 API 备用入口…\n'
		url="https://api.github.com/repos/$REPOSITORY/contents/openwrt/install.sh?ref=main"
		download_https "$stage/install.sh" "$url" 60 'Accept: application/vnd.github.raw+json' || \
			fail 'Cannot download the latest installer. 请检查路由器自身的 DNS 和 HTTPS 连接（raw.githubusercontent.com / api.github.com）。Existing service/data were not changed.'
	fi
	if [ ! -s "$stage/install.sh" ] || ! sh -n "$stage/install.sh"; then
		fail 'Downloaded installer is empty or invalid.'
	fi
	target=$(installer_version "$stage/install.sh") || fail 'Downloaded installer has no unique release version.'
	installed_version=''
	if [ -r /usr/share/daed-router/version ]; then
		IFS= read -r installed_version </usr/share/daed-router/version || :
		installed_version=${installed_version%%-*}
	fi
	for minimum in "${release#openwrt-v}" "$installed_version"; do
		if ! version_at_least "$target" "$minimum"; then
			fail 'Downloaded installer is older than this script/installation. Retry after the upstream cache refreshes; existing service/data were not changed.'
		fi
	done
	printf '目标版本：%s，开始安装/更新。\n' "$target"
	set -- --install
	[ -z "$first_core" ] || set -- "$@" --core "$first_core"
	[ "$custom_stage" = 0 ] || set -- "$@" --staging-dir "$stage_parent"
	sh "$stage/install.sh" "$@"
}
cleanup() {
	result=$?
	trap - EXIT HUP INT TERM
	if [ "$result" -ne 0 ] && [ "$stopped" = 1 ]; then
		# Package maintainer scripts may have restarted the managed service.
		if [ -x /etc/init.d/daed ]; then /etc/init.d/daed stop >/dev/null 2>&1 || :; fi
		if [ "$recoverable" = 1 ] && restore_previous_install; then
			printf 'NaiLink: Update failed; previous installation and service state restored. Backup: %s\n' "${backup:-not needed}" >&2
		else
			if [ -x /etc/init.d/daed ]; then /etc/init.d/daed stop >/dev/null 2>&1 || :; fi
			printf 'NaiLink: Operation did not complete. Service was stopped. Backup: %s\n' "${backup:-not created}" >&2
		fi
	fi
	[ -z "$backup_tmp" ] || rm -f "$backup_tmp"
	[ -z "$stage" ] || rm -rf "$stage"
	exit "$result"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

while [ "$#" -gt 0 ]; do
	case "$1" in
	--release) [ "$#" -ge 2 ] || fail 'Missing release tag.'; release=$2; explicit_release=1; shift 2 ;;
	--asset-dir) [ "$#" -ge 2 ] || fail 'Missing asset directory.'; asset_dir=$2; shift 2 ;;
	--local-cores) local_cores=1; shift ;;
	--staging-dir)
		[ "$#" -ge 2 ] || fail 'Missing staging directory.'
		case "$2" in /*) stage_parent=$2 ;; *) fail 'Staging directory must be an absolute path.' ;; esac
		custom_stage=1; shift 2 ;;
	--menu) menu=1; shift ;;
	--latest) latest_release=1; shift ;;
	--update-only) update_only=1; explicit_action=1; shift ;;
	--core) [ "$#" -ge 2 ] || fail 'Missing first-install core.'; first_core=$2; shift 2 ;;
	--prepare-timeout)
		[ "$#" -ge 2 ] || fail 'Missing preparation timeout.'
		if ! printf '%s\n' "$2" | grep -Eq '^[1-9][0-9]{0,2}$' || [ "$2" -gt 900 ]; then fail 'Invalid preparation timeout.'; fi
		prepare_timeout=$2; shift 2 ;;
	--install|--uninstall|--reinstall) action=${1#--}; explicit_action=1; shift ;;
	--check) mode=check; explicit_action=1; shift ;;
	--dry-run) mode=dry-run; explicit_action=1; shift ;;
	--help|-h) usage; exit 0 ;;
	*) usage; fail "Unknown option: $1" ;;
	esac
done
[ "$menu" != 1 ] || [ "$explicit_action" = 0 ] || fail '--menu cannot be combined with action/check/dry-run flags.'
if [ "$menu" = auto ]; then
	menu=0
	if [ "$explicit_action" = 0 ] && [ -t 0 ]; then menu=1; fi
fi
[ "$mode" != check ] || [ "$action" = install ] || fail '--check cannot be combined with uninstall/reinstall.'
[ "$update_only" != 1 ] || [ "$action" = install ] || fail '--update-only requires install/update mode.'
if [ "$latest_release" = 1 ] && { [ "$explicit_release" = 1 ] || [ -n "$asset_dir" ] || [ "$action" != install ] || [ "$update_only" = 1 ]; }; then
	fail '--latest is for installation or environment checks and cannot be combined with a fixed release, local assets, uninstall/reinstall or update-only.'
fi
case "$release" in ''|*[!a-zA-Z0-9._-]*) fail 'Invalid release tag.' ;; esac
[ "$(id -u)" = 0 ] || fail 'Run on the router as root.'
if [ ! -r /etc/openwrt_release ] || ! command -v uci >/dev/null 2>&1; then
	fail 'Requires OpenWrt / ImmortalWrt / iStoreOS.'
fi
[ "$menu" != 1 ] || show_menu
if [ "$custom_stage" = 1 ] && [ "$action" != uninstall ]; then
	stage_parent=$(CDPATH='' cd -- "$stage_parent" && pwd -P) || fail 'Staging directory does not exist.'
fi
case "$first_core" in
	'') ;;
	sing-box|mihomo)
		if [ "$action" != install ] || [ "$update_only" = 1 ]; then fail '--core is for a first installation.'; fi ;;
	*) fail 'Invalid first-install core. Select sing-box or mihomo.' ;;
esac
if [ "$latest_release" = 1 ] && [ "$action" = install ]; then install_latest_release; exit 0; fi
if [ "$latest_install" = 1 ]; then install_latest; exit 0; fi
# Kernel-held lock: it also releases on interruption/SIGKILL. Never unlink the
# file, otherwise a second process could lock a different inode at the same path.
if [ "$mode" = install ]; then
	command -v flock >/dev/null 2>&1 || fail 'Requires the firmware-provided flock utility.'
	mkdir -p /var/lock
	exec 9>/var/lock/daed-install.lock
	flock -n 9 || fail 'Another NaiLink installation/removal is running. Try again after it finishes.'
fi
if [ "$action" != uninstall ]; then
	[ -r /www/luci-static/resources/luci.js ] || fail 'Install the firmware-provided LuCI first.'
	machine=$(uname -m)
	case "$machine" in x86_64|aarch64|armv7|armv7l|mips|mipsel|mipsle) ;;
	*) fail "Unsupported CPU: $machine. This release provides x86_64, ARM64 and experimental ARMv7/MIPS32/MIPSel32 packages; ARMv5/v6 and MIPS64 are not supported." ;; esac
	for tool in jsonfilter sha256sum awk mktemp; do
		command -v "$tool" >/dev/null 2>&1 || fail "Missing tool: $tool"
	done
	[ -r /usr/share/libubox/jshn.sh ] || fail 'Install the firmware-provided jshn package first.'
fi

if command -v apk >/dev/null 2>&1; then
	format=apk
	if [ "$action" != uninstall ]; then
		apk_version=$(apk --version) || fail 'Cannot read apk-tools version.'
		printf '%s\n' "$apk_version" | grep -Eq '^apk-tools v?3\.' || fail 'These APK packages require apk-tools 3.x. Use compatible firmware; no package manager or firmware is replaced.'
		# --print-arch returns APK's compile-time default, not the database's
		# accepted architectures (e.g. aarch64 vs OpenWrt aarch64_generic).
		architectures=''
		if [ -e /etc/apk/arch ]; then
			[ -r /etc/apk/arch ] || fail 'Cannot read /etc/apk/arch.'
			architectures=$(awk 'NF {$1=$1; if (NF!=1 || $1!~/^[a-zA-Z0-9_+-]+$/) exit 1; print $1}' /etc/apk/arch) || fail 'Invalid APK architecture configuration.'
		fi
		# APK itself falls back to its default only when this list is empty.
		if [ -z "$architectures" ]; then
			architectures=$(apk --print-arch) || fail 'Cannot read apk architecture.'
		fi
	fi
elif command -v opkg >/dev/null 2>&1; then
	format=ipk
	architectures=$(opkg print-architecture | awk '$1=="arch" && $2!="all" && $2!="noarch" {print $3, $2}' | sort -rn | awk '{print $2}')
else
	fail 'Neither opkg nor apk is available.'
fi

installed() {
	if [ "$format" = apk ]; then apk info --exists "$1" >/dev/null 2>&1
	else opkg status "$1" 2>/dev/null | grep -q '^Status:.* installed'; fi
}

rules_tree_digest() (
	# OpenWrt's BusyBox ash supports pipefail. A failed producer must not hash as success.
	# shellcheck disable=SC3040
	set -o pipefail
	tar -cf - -C / etc/daed/geodata | sha256sum | cut -d ' ' -f1
)

rules_archive_digest() (
	# shellcheck disable=SC3040
	set -o pipefail
	gzip -dc "$1" | sha256sum | cut -d ' ' -f1
)

prepare_backup() {
	[ ! -L "$backup_dir" ] || fail 'Unsafe configuration backup directory.'
	mkdir -p "$backup_dir"
	chmod 700 "$backup_dir"

	# Only split a recognizable managed rules tree. Custom root-level DATs and
	# unrecognized geodata layouts stay in the configuration archive.
	if [ -d /etc/daed/geodata ] && [ ! -L /etc/daed/geodata ] && [ -L /etc/daed/geodata/current ]; then
		active_batch=$(readlink /etc/daed/geodata/current)
		if printf '%s\n' "$active_batch" | grep -Eq '^data-[0-9]+$' && \
			[ ! -L "/etc/daed/geodata/$active_batch" ] && \
			[ -f /etc/daed/geodata/current/geoip.dat ] && \
			[ -f /etc/daed/geodata/current/geosite.dat ] && \
			[ -s /etc/daed/geodata/current/geoip.dat ] && [ -s /etc/daed/geodata/current/geosite.dat ]; then
			rules_digest=$(rules_tree_digest) || fail 'Cannot back up managed rule data: cannot read the current tree.'
			[ ! -L "$backup_dir/geodata" ] || fail 'Unsafe rule data backup directory.'
			mkdir -p "$backup_dir/geodata"
			chmod 700 "$backup_dir/geodata"
			rules_archive="$backup_dir/geodata/$rules_digest.tar.gz"
			[ ! -L "$rules_archive" ] || fail 'Unsafe rule data backup file.'
			if [ ! -f "$rules_archive" ] || [ "$(rules_archive_digest "$rules_archive")" != "$rules_digest" ]; then
				# Finish the potentially large write before stopping the service.
				backup_tmp=$(mktemp "$backup_dir/geodata/.backup.XXXXXX")
				tar -czf "$backup_tmp" -C / etc/daed/geodata || fail 'Cannot back up managed rule data.'
				[ "$(rules_archive_digest "$backup_tmp")" = "$rules_digest" ] || fail 'Cannot back up managed rule data: the archived tree could not be verified.'
				mv -f "$backup_tmp" "$rules_archive"
				backup_tmp=''
			fi
			printf '%s\n' 'etc/daed/geodata' > "$stage/backup-exclude"
		fi
	fi

}

filesystem_space() {
	df -Pk "$1" 2>/dev/null | awk 'NR == 2 && $4 ~ /^[0-9]+$/ && NF >= 6 {print $4, $1, $6; found=1} END {exit !found}'
}

package_payload_kib() (
	# Native size metadata is measured after the release checksum has passed.
	# Read the local archives only, with no package-manager state change.
	# shellcheck disable=SC3040
	set -o pipefail
	if [ "$format" = apk ]; then
		apk adbdump "$1" | awk '/^  installed-size: [0-9]+$/ {size=$2; count++} END {if (count!=1) exit 1; print int((size+1023)/1024)}'
	else
		(tar -xzOf "$1" ./control.tar.gz 2>/dev/null || tar -xzOf "$1" control.tar.gz 2>/dev/null) |
			tar -xzO -f - ./control | awk '/^Installed-Size: [0-9]+$/ {size=$2; count++} END {if (count!=1) exit 1; print int((size+1023)/1024)}'
	fi
)

check_upgrade_space() {
	if ! root_space=$(filesystem_space /usr/bin) || ! backup_space=$(filesystem_space "$backup_dir"); then
		printf 'NaiLink: Cannot report filesystem capacity; validated downloads and backup writes remain required.\n' >&2
		return 0
	fi
	set -- /etc/config/daed
	[ ! -d /etc/daed ] || set -- "$@" /etc/daed
	config_kib=$(du -sk "$@" | awk '{total += $1} END {print total+0}')
	if [ -n "$rules_archive" ]; then
		rules_kib=$(du -sk /etc/daed/geodata | awk 'NR == 1 {print $1+0}')
		config_kib=$((config_kib - rules_kib))
	fi
	# Allow both the stopped-service snapshot and the failed-attempt snapshot.
	backup_kib=$((config_kib * 2 + 256))
	if [ "${backup_space%% *}" -lt "$backup_kib" ]; then
		fail 'Not enough space for the configuration backup. Existing service/data were not changed.'
	fi
	if ! { new_kib=$(package_payload_kib "$stage/$runtime_file") &&
		new_luci_kib=$(package_payload_kib "$stage/$plugin_file") &&
		old_kib=$(package_payload_kib "$rollback_runtime") &&
		old_luci_kib=$(package_payload_kib "$rollback_plugin"); }; then
		fail 'Cannot read native package sizes for safe upgrade preparation. Existing service/data were not changed.'
	fi
	new_kib=$((new_kib + new_luci_kib))
	old_kib=$((old_kib + old_luci_kib))
	# The verified archives already occupy their staging filesystems. Future
	# package writes are serial, so reserve the larger payload plus metadata.
	install_kib=$new_kib
	[ "$old_kib" -le "$install_kib" ] || install_kib=$old_kib
	install_kib=$((install_kib + 1024))
	if [ "${root_space#* }" = "${backup_space#* }" ]; then
		install_kib=$((install_kib + backup_kib))
	fi
	if [ "${root_space%% *}" -lt "$install_kib" ]; then
		fail 'Not enough space for new and rollback packages. Existing service/data were not changed.'
	fi
}

write_configuration_backup() {
	archive_path=$1
	rules_ref=$2
	shift 2
	[ ! -d /etc/daed ] || set -- "$@" etc/daed
	backup_tmp=$(mktemp "$backup_dir/.backup.XXXXXX") || return 1
	if [ -z "$rules_ref" ]; then
		tar -czf "$backup_tmp" -C / "$@" || return 1
	else
		tar -czf "$backup_tmp" -C / -X "$stage/backup-exclude" "$@" || return 1
	fi
	tar -tzf "$backup_tmp" >/dev/null || return 1
	[ -z "$rules_ref" ] || printf 'geodata/%s\n' "${rules_ref##*/}" > "$archive_path.rules" || return 1
	mv "$backup_tmp" "$archive_path" || return 1
	backup_tmp=''
}

restore_rules_snapshot() {
	[ -n "$rules_archive" ] || return 0
	[ "$(rules_tree_digest 2>/dev/null)" != "$rules_digest" ] || return 0
	[ "$(rules_archive_digest "$rules_archive")" = "$rules_digest" ] || return 1
	[ ! -L /etc/daed ] || return 1
	mkdir -p /etc/daed || return 1
	rules_restore=$(mktemp -d /etc/daed/.rules-restore.XXXXXX) || return 1
	tar -xzf "$rules_archive" -C "$rules_restore" || return 1
	if [ -e /etc/daed/geodata ] || [ -L /etc/daed/geodata ]; then
		mv /etc/daed/geodata "$rules_restore/previous" || return 1
	fi
	if ! mv "$rules_restore/etc/daed/geodata" /etc/daed/geodata; then
		if [ -e "$rules_restore/previous" ] || [ -L "$rules_restore/previous" ]; then
			mv "$rules_restore/previous" /etc/daed/geodata || :
		fi
		return 1
	fi
	rm -rf "$rules_restore"
}

restore_previous_install() {
	# Never restart a partially replaced installation.
	if [ "$packages_changed" = 1 ]; then
		[ "$rollback_ready" = 1 ] && [ "$backup_verified" = 1 ] || return 1
		printf 'NaiLink: Restoring verified previous native packages…\n' >&2
		uci set daed.main.enabled=0 && uci commit daed || return 1
		if [ "$format" = apk ]; then
			apk add --allow-untrusted "$rollback_runtime" "$rollback_plugin" || return 1
		else
			opkg --force-downgrade install "$rollback_runtime" "$rollback_plugin" || return 1
		fi
		/etc/init.d/daed stop >/dev/null 2>&1 || return 1
		waited=0
		while pidof daed >/dev/null 2>&1; do
			[ "$waited" -lt 35 ] || return 1
			sleep 1; waited=$((waited + 1))
		done
		installed daed-router && installed luci-app-daed-router || return 1
		[ "$(cat /usr/share/daed-router/version)" = "$previous_version" ] || return 1
		# Preserve the failed attempt too, including any database/WAL written by
		# package scripts. Refuse to overwrite it if this extra backup fails.
		failed_backup="$backup_dir/failed-update-$(date -u +%Y%m%dT%H%M%SZ)-$$.tar.gz"
		failed_rules=''
		if [ -n "$rules_archive" ] && [ "$(rules_tree_digest 2>/dev/null)" = "$rules_digest" ] &&
			[ "$(rules_archive_digest "$rules_archive")" = "$rules_digest" ]; then
			failed_rules=$rules_archive
		fi
		write_configuration_backup "$failed_backup" "$failed_rules" etc/config/daed || return 1
		# Do not replay a WAL produced by the failed/new process over the old DB.
		if tar -tzf "$backup" | grep -q '^etc/daed/wing.db$'; then
			rm -f /etc/daed/wing.db-wal /etc/daed/wing.db-shm
		fi
		tar -xzf "$backup" -C / || return 1
		restore_rules_snapshot || return 1
		# Older releases used a regular executable and had no repair hook.
		if [ -f /usr/libexec/daed/repair-gateway ]; then
			/bin/sh /usr/libexec/daed/repair-gateway || return 1
		fi
		/etc/init.d/rpcd reload >/dev/null 2>&1 || :
	fi
	if [ "$was_autostart" = 1 ]; then /etc/init.d/daed enable || return 1
	else /etc/init.d/daed disable || return 1; fi
	if [ "$was_running" = 1 ]; then
		/etc/init.d/daed start || return 1
		listen=$(/usr/libexec/daed/check --listen) || return 1
		wait_management_http "$listen" || return 1
	fi
	return 0
}

uninstall_daed() {
	# Only package names belonging to NaiLink are eligible; never recurse through
	# reverse dependencies or force removal of another application's packages.
	if [ "$format" = apk ]; then names=$(apk info); else names=$(opkg list-installed | awk '{print $1}'); fi
	remove=''
	for package in $names; do
		case "$package" in luci-i18n-daed-*) remove="$remove $package" ;; esac
	done
	# opkg processes removals in order: remove dependents before their runtime.
	for package in luci-app-daed-router luci-app-daed daed-router daed; do
		if installed "$package"; then remove="$remove $package"; fi
	done
	if [ "$mode" = dry-run ]; then
		printf 'NaiLink: Uninstall dry run; eligible packages:%s. Data would be backed up and cleared.\n' "${remove:- none}"
		return
	fi
	for directory in /etc/daed /root/daed-backups; do
		[ ! -L "$directory" ] || fail "Refusing to clear a symlinked directory: $directory"
	done
	[ ! -x /usr/libexec/daed/nailink-maintenance ] || /usr/libexec/daed/nailink-maintenance stop || fail 'Cannot stop NaiLink maintenance before uninstall.'
	if [ -x /etc/init.d/daed ]; then
		stopped=1
		/etc/init.d/daed stop || fail 'Cannot stop NaiLink before uninstall.'
	elif pidof daed >/dev/null 2>&1; then
		stopped=1
		killall -TERM daed || fail 'Cannot stop unmanaged NaiLink.'
	fi
	waited=0
	while pidof daed >/dev/null 2>&1; do
		[ "$waited" -lt 35 ] || fail 'NaiLink is still running; uninstall and backup were not attempted.'
		sleep 1; waited=$((waited + 1))
	done
	set --
	for path in etc/daed etc/config/daed etc/init.d/daed usr/bin/daed usr/share/daed-router/version; do
		if [ -e "/$path" ] || [ -L "/$path" ]; then set -- "$@" "$path"; fi
	done
	if [ "$#" -gt 0 ]; then
		mkdir -p /root/daed-backups
		chmod 700 /root/daed-backups
		backup="/root/daed-backups/uninstall-$(date -u +%Y%m%dT%H%M%SZ)-$$.tar.gz"
		tar -czf "$backup" -C / "$@" || fail 'Backup failed; NaiLink was not removed.'
		chmod 600 "$backup"
		tar -tzf "$backup" >/dev/null || fail 'Backup verification failed; NaiLink was not removed.'
	fi
	if [ -n "$remove" ]; then
		if [ "$format" = apk ]; then
			# APK automatically removes orphan dependencies. Keep existing BTF
			# and networking/runtime dependencies in world before deleting NaiLink.
			keep=''
			for package in vmlinux-btf ca-bundle jshn jsonfilter uclient-fetch kmod-sched-core kmod-sched-bpf kmod-veth v2ray-geoip v2ray-geosite luci-base luci-compat rpcd rpcd-mod-luci uhttpd uhttpd-mod-ubus; do
				if installed "$package"; then keep="$keep $package"; fi
			done
			# Each argument is a fixed installed package name, never an option.
			# shellcheck disable=SC2086
			[ -z "$keep" ] || apk add --no-network --no-scripts $keep || fail 'Cannot retain existing runtime dependencies; nothing was uninstalled.'
			# shellcheck disable=SC2086
			apk del $remove || fail 'Package removal failed; backup and remaining data were retained.'
		else
			# shellcheck disable=SC2086
			opkg remove $remove || fail 'Package removal failed; backup and remaining data were retained.'
		fi
		for package in $remove; do
			if installed "$package"; then fail "Package is still installed: $package. Data was retained."; fi
		done
	fi
	[ ! -x /etc/init.d/daed ] || /etc/init.d/daed disable
	# Package scripts must not have restarted NaiLink before data is cleared.
	if pidof daed >/dev/null 2>&1; then fail 'NaiLink restarted during removal; data was retained.'; fi
	# Fixed paths only; never follow data directory symlinks or touch other apps.
	rm -rf /etc/daed
	rm -rf /var/run/daed-maintenance
	rm -f /usr/libexec/daed/nailink-maintenance
	rm -f /etc/config/daed /etc/config/daed.apk-new /etc/config/daed.opkg-dist /etc/init.d/daed /usr/bin/daed /usr/sbin/daed-router-setup /usr/sbin/nailink
	rm -f /usr/libexec/daed/check /usr/libexec/daed/btf-probe /usr/share/daed-router/version
	rm -rf /usr/libexec/daed/components
	rm -f /usr/libexec/daed/cores/sing-box /usr/libexec/daed/cores/mihomo /usr/libexec/daed/cores/mihomo.previous-*
	rmdir /usr/libexec/daed/cores 2>/dev/null || :
	rm -f /usr/libexec/daed/luci-proxy /www/cgi-bin/daed-router
	rm -f /usr/libexec/daed/luci-proxy.bin /usr/libexec/daed/repair-gateway
	rm -f /usr/share/daed-router/luci-proxy.sha256 /usr/libexec/daed/gateway-check
	for link in /etc/rc.d/[SK][0-9][0-9]daed; do [ ! -L "$link" ] || rm -f "$link"; done
	/etc/init.d/rpcd reload >/dev/null 2>&1 || :
	printf 'NaiLink: Uninstalled. Configuration/database backup: %s. Existing BTF retained.\n' "${backup:-no existing data}"
	stopped=0
}

if [ "$action" = uninstall ]; then uninstall_daed; exit 0; fi
stage=$(mktemp -d "$stage_parent/daed-install.XXXXXX") || fail 'Cannot create staging directory.'
[ "$update_only" != 1 ] || prepare_deadline=$(($(download_clock) + prepare_timeout))
if [ -n "$asset_dir" ]; then
	[ -d "$asset_dir" ] || fail 'Asset directory does not exist.'
	asset_dir=$(cd "$asset_dir" && pwd -P)
fi
[ "$local_cores" = 0 ] || [ -n "$asset_dir" ] || fail '--local-cores requires --asset-dir.'

fetch() {
	name=$1
	case "$name" in ''|.*|*[!a-zA-Z0-9._-]*) fail 'Invalid asset filename.' ;; esac
	if [ -n "$asset_dir" ]; then
		cp "$asset_dir/$name" "$stage/$name" || fail "Missing local asset: $name"
	else
		asset_timeout=180
		case "$name" in *.ipk|*.apk) asset_timeout=600 ;; esac
		if ! download_release_asset "$name" "$stage/$name" "$asset_timeout"; then
			printf 'NAILINK_DOWNLOAD_ERROR=%s\n' "$dl_error" >&2
			fail "Cannot download $name. Both official GitHub routes were tried when available. Check router DNS, HTTPS access, CA certificates and system time. Existing service/data were not changed."
		fi
	fi
}

check_environment() {
	if [ -z "$first_core" ]; then
		sh "$1" --check > "$stage/compatibility.json"
	else
		if sh "$1" --check --core "$first_core" --mode tproxy --first-core-preflight > "$stage/compatibility.json"; then
			first_core_mode=tproxy
		else
			first_core_mode=tun
			sh "$1" --check --core "$first_core" --mode tun --first-core-preflight > "$stage/compatibility.json"
		fi
	fi
}

# A source checkout can run --check before the first release is published.
source_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
if [ "$mode" = check ] && [ -r "$source_dir/files/daed-check" ]; then
	check_result=0
	check_environment "$source_dir/files/daed-check" || check_result=$?
	cat "$stage/compatibility.json"
	exit "$check_result"
fi
fetch manifest.tsv
[ "$(head -n 1 "$stage/manifest.tsv")" = '# daed-openwrt-manifest-v1' ] || fail 'Unknown manifest format.'
awk -F '\t' '!/^#/ && NF && (NF!=6 || $1!~/^(ipk|apk|support)$/ || $3!~/^(daed-router|luci-app-daed-router|check|btf-probe)$/) {bad=1} END {exit bad}' "$stage/manifest.tsv" || fail 'Malformed manifest.'

record() {
	awk -F '\t' -v fmt="$1" -v arch="$2" -v pkg="$3" '$1==fmt && $2==arch && $3==pkg {line=$0; count++} END {if(count!=1) exit 1; print line}' "${4:-$stage}/manifest.tsv"
}
record_size() (
	file=$(printf '%s\n' "$1" | cut -f4)
	case "$file" in ''|.*|*[!a-zA-Z0-9._-]*) exit 1 ;; esac
	bytes=$(awk -F '\t' -v file="$file" '
		$1 == "# size" && $2 == file {
			if (++count != 1 || NF != 3 || $3 !~ /^[1-9][0-9]*$/ || length($3)>10) invalid=1
			size=$3
		}
		END {if (invalid) exit 1; print (count ? size : 0)}
	' "$2/manifest.tsv") || exit 1
	if [ "$bytes" = 0 ] && [ -n "$3" ] && [ -f "$3/$file" ] && command -v wc >/dev/null 2>&1; then
		bytes=$(wc -c < "$3/$file") || exit 1
	fi
	printf '%s\n' "$bytes"
)
check_staging_space() {
	[ "$1" -gt 0 ] || return 0
	if ! staging_space=$(filesystem_space "$stage"); then return 0; fi
	staging_kib=$(( ($1 + 1023) / 1024 + 256 ))
	if [ "${staging_space%% *}" -lt "$staging_kib" ]; then
		fail "Not enough staging space in $stage_parent (need at least ${staging_kib} KiB for downloads with known sizes). Use --staging-dir with a larger filesystem. Existing service/data were not changed."
	fi
}
verify_record() {
	row=$1
	file=$(printf '%s\n' "$row" | cut -f4)
	hash=$(printf '%s\n' "$row" | cut -f5)
	if [ "${#hash}" != 64 ] || ! printf '%s\n' "$hash" | grep -Eq '^[a-f0-9]+$'; then fail 'Invalid checksum.'; fi
	fetch "$file"
	printf '%s  %s\n' "$hash" "$stage/$file" | sha256sum -c - >/dev/null || fail "Checksum mismatch: $file"
}
# A same-version package transaction may do nothing, including skipping its
# postinst. Recover missing private gateway files only from the local runtime
# already selected for this architecture. Never unpack a runtime over /.
recover_gateway_files() (
	for parent in /usr/libexec /usr/libexec/daed /usr/share/daed-router; do
		[ -d "$parent" ] && [ ! -L "$parent" ] || exit 1
	done
	set -- usr/libexec/daed/luci-proxy.bin usr/share/daed-router/luci-proxy.sha256 \
		usr/libexec/daed/repair-gateway usr/libexec/daed/gateway-check
	missing=0
	for item do
		[ ! -L "/$item" ] && { [ ! -e "/$item" ] || [ -f "/$item" ]; } || exit 1
		[ -s "/$item" ] || missing=1
	done
	[ "$missing" = 1 ] || exit 0
	archive="$stage/$runtime_file"
	expected=$(printf '%s\n' "$runtime" | cut -f5)
	printf '%s  %s\n' "$expected" "$archive" | sha256sum -c - >/dev/null || exit 1
	scratch="$stage/gateway"
	mkdir -m 0700 "$scratch" || exit 1
	if [ "$format" = apk ]; then
		apk extract --no-network --allow-untrusted --no-chown --destination "$scratch" "$archive" || exit 1
	else
		tar -xzOf "$archive" ./data.tar.gz | tar -xzf - -C "$scratch" \
			"./$1" "./$2" "./$3" "./$4" || exit 1
	fi
	for item do
		[ -f "$scratch/$item" ] && [ -s "$scratch/$item" ] && [ ! -L "$scratch/$item" ] || exit 1
	done
	temp=''
	trap '[ -z "$temp" ] || rm -f "$temp"' EXIT
	for item do
		[ ! -s "/$item" ] || continue
		temp=$(mktemp "/${item%/*}/.nailink.XXXXXX") || exit 1
		case "$item" in *.sha256) perm=0644 ;; *) perm=0755 ;; esac
		cat "$scratch/$item" > "$temp" && chmod "$perm" "$temp" && mv -f "$temp" "/$item" || exit 1
		temp=''
		printf 'NaiLink: 已从校验通过的安装包恢复 /%s。\n' "$item"
	done
)

prepare_rollback_manifest() {
	for original in /etc/daed /etc/config/daed /etc/daed/wing.db /etc/daed/wing.db-wal /etc/daed/wing.db-shm; do
		[ ! -L "$original" ] || fail 'Cannot prepare rollback for symlinked configuration/database. Existing service/data were not changed; back up the external data before a manual upgrade.'
	done
	previous_version=$(cat /usr/share/daed-router/version)
	printf '%s\n' "$previous_version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$' || fail 'Cannot prepare rollback: installed version is unknown.'
	rollback_release="openwrt-v${previous_version%-*}"
	rollback_assets=''
	if [ -n "$asset_dir" ]; then
		rollback_assets="$asset_dir/rollback"
		if [ "$previous_version" = "$version-1" ] && [ ! -e "$rollback_assets" ] && [ ! -L "$rollback_assets" ]; then
			rollback_assets=$asset_dir
		fi
	fi
	rollback_dir="$stage/rollback"
	mkdir "$rollback_dir"
	# Fetch in a subshell so the current manifest/release/filenames do not change.
	(
		stage=$rollback_dir
		release=$rollback_release
		asset_dir=$rollback_assets
		fetch manifest.tsv
		[ "$(head -n 1 "$stage/manifest.tsv")" = '# daed-openwrt-manifest-v1' ] || fail 'Invalid rollback manifest.'
	) || fail 'Cannot prepare verified rollback packages. Existing service/data were not changed.'
	rollback_runtime_row=$(record "$format" "$selected_arch" daed-router "$rollback_dir") || fail 'Rollback package is unavailable for this firmware architecture.'
	rollback_plugin_row=$(record "$format" all luci-app-daed-router "$rollback_dir") || fail 'Rollback LuCI package is unavailable.'
	for old in "$rollback_runtime_row" "$rollback_plugin_row"; do
		[ "$(printf '%s\n' "$old" | cut -f6)" = "${previous_version%-*}" ] || fail 'Rollback version mismatch.'
		case "$(printf '%s\n' "$old" | cut -f4)" in *."$format") ;; *) fail 'Rollback package format mismatch.' ;; esac
	done
}
prepare_rollback() {
	(
		stage=$rollback_dir
		release=$rollback_release
		asset_dir=$rollback_assets
		verify_record "$rollback_runtime_row"
		verify_record "$rollback_plugin_row"
	) || fail 'Cannot prepare verified rollback packages. Existing service/data were not changed.'
	rollback_runtime="$rollback_dir/$(printf '%s\n' "$rollback_runtime_row" | cut -f4)"
	rollback_plugin="$rollback_dir/$(printf '%s\n' "$rollback_plugin_row" | cut -f4)"
	rollback_ready=1
}
support=$(record support all check) || fail 'Manifest has no unique compatibility checker.'
[ "$(printf '%s\n' "$support" | cut -f4)" = daed-check ] || fail 'Unexpected checker filename.'
verify_record "$support"
# Linux often reports 'mips' for both byte orders. Select the native package
# architecture first, rather than guessing endianness from uname alone.
runtime=''
selected_arch=''
probe_cpu=''
for architecture in $architectures; do
	case "$machine:$architecture" in
	x86_64:x86_64) candidate_cpu=x86_64 ;;
	aarch64:aarch64|aarch64:aarch64_*) candidate_cpu=arm64 ;;
	armv7:arm_cortex-a*|armv7l:arm_cortex-a*) candidate_cpu=armv7 ;;
	mips:mipsel_*|mipsel:mipsel_*|mipsle:mipsel_*) candidate_cpu=mipsle ;;
	mips:mips_*) candidate_cpu=mips ;;
	*) continue ;;
	esac
	if runtime=$(record "$format" "$architecture" daed-router); then
		selected_arch=$architecture; probe_cpu=$candidate_cpu; break
	fi
done
[ -n "$selected_arch" ] || fail "No $format runtime for CPU $machine and the firmware's package architectures: $architectures"
probe_record=$(record support "$probe_cpu" btf-probe) || fail 'Manifest has no unique BTF parser for this CPU.'
[ "$(printf '%s\n' "$probe_record" | cut -f4)" = "btf-probe-$probe_cpu" ] || fail 'Unexpected BTF parser filename.'
[ "$(printf '%s\n' "$probe_record" | cut -f6)" = "$(printf '%s\n' "$support" | cut -f6)" ] || fail 'BTF parser and checker versions do not match.'
verify_record "$probe_record"
chmod 700 "$stage/btf-probe-$probe_cpu"
run_compatibility_check() {
	DAED_BTF_PROBE="$stage/btf-probe-$probe_cpu" DAED_BTF_CANDIDATE="${1:-}" check_environment "$stage/daed-check"
}
btf_package() {
	if command -v timeout >/dev/null 2>&1; then timeout 90 "$@"; else "$@"; fi
}
only_missing_btf() {
	[ "$mode" = install ] || return 1
	[ "$(jsonfilter -i "$stage/compatibility.json" -e '@.core')" = dae ] || return 1
	[ "$(jsonfilter -i "$stage/compatibility.json" -e '@.checks[*].status' | grep -c '^error$')" = 1 ] || return 1
	jsonfilter -i "$stage/compatibility.json" -e '@.checks[*].code' | grep -qx btf_missing
}
repair_btf_from_feed() {
	printf 'NaiLink: 检查本固件软件源中是否有内核 %s 对应的 vmlinux-btf…\n' "$btf_kernel"
	# Keep native signatures, architecture and dependency checks. Do not add
	# external feeds, replace the kernel, or force an incompatible package.
	if [ "$format" = apk ]; then
		btf_package apk update || return 1
		btf_version=$(apk search -x vmlinux-btf | awk '$1 ~ /^vmlinux-btf-/ {sub(/^vmlinux-btf-/, "", $1); print $1}' | sort -u)
	else
		btf_package opkg update || return 1
		btf_version=$(opkg info vmlinux-btf | awk '$1 == "Version:" {print $2}' | sort -u)
	fi
	# Refuse missing/ambiguous versions and a same-CPU but different kernel.
	btf_revision=${btf_version#"$btf_kernel"-}
	[ "$btf_revision" != "$btf_version" ] || return 1
	case "$btf_revision" in ''|*[!0-9r]*) return 1 ;; esac
	printf '%s\n' "$btf_revision" | grep -Eq '^r?[0-9]+$' || return 1
	if [ "$format" = apk ]; then
		btf_package apk add "vmlinux-btf=$btf_version" || return 1
	else
		btf_package opkg install vmlinux-btf || return 1
	fi
	printf 'NaiLink: 已补齐匹配的 BTF，重新验证解析和内核能力…\n'
	run_compatibility_check
}
firmware_value() {
	# These fields are single-quoted in stock OpenWrt. Parse them as data.
	awk -F "'" -v key="$1" '
		$1==key"=" && NF==3 && $3=="" {value=$2; count++}
		END {if (count!=1) exit 1; print value}
	' /etc/openwrt_release
}
installed_kernel_version() {
	if [ "$format" = apk ]; then
		kernel_metadata=$(apk list --installed kernel) || return 1
		printf '%s\n' "$kernel_metadata" | awk '
			$1~/^kernel-[0-9]/ {version=substr($1,8); count++}
			END {if (count!=1) exit 1; print version}
		'
	else
		kernel_metadata=$(opkg status kernel) || return 1
		printf '%s\n' "$kernel_metadata" | awk '
			$1=="Package:" && $2=="kernel" {package=1}
			$1=="Status:" && $NF=="installed" {installed=1}
			$1=="Version:" {version=$2; count++}
			END {if (!package || !installed || count!=1) exit 1; print version}
		'
	fi
}
repair_btf_from_release() {
	btf_firmware=$(firmware_value DISTRIB_ID) || return 1
	btf_release=$(firmware_value DISTRIB_RELEASE) || return 1
	btf_revision_id=$(firmware_value DISTRIB_REVISION) || return 1
	btf_target=$(firmware_value DISTRIB_TARGET) || return 1
	btf_arch=$(firmware_value DISTRIB_ARCH) || return 1
	btf_taints=$(firmware_value DISTRIB_TAINTS) || return 1
	[ -z "$btf_taints" ] && [ "$btf_arch" = "$selected_arch" ] || return 1
	btf_kernel_package=$(installed_kernel_version) || return 1
	btf_identity=$(printf '%s\n' "$btf_firmware" "$btf_release" "$btf_revision_id" \
		"$btf_target" "$btf_arch" "$format" "$btf_kernel" "$btf_kernel_package" | sha256sum)
	btf_record=$(record '# kernel-btf' "${btf_identity%% *}" "$probe_cpu") || return 1
	btf_asset=$(printf '%s\n' "$btf_record" | cut -f4)
	case "$btf_asset" in nailink-btf-*.btf) ;; *) fail 'Unexpected matching kernel BTF filename.' ;; esac
	[ "$(printf '%s\n' "$btf_record" | cut -f6)" = "$(printf '%s\n' "$support" | cut -f6)" ] ||
		fail 'Kernel BTF and compatibility checker versions do not match.'
	verify_record "$btf_record"
	printf 'NaiLink: 找到与 %s %s / %s / %s 完全匹配的 BTF，正在验证 dae 内核能力…\n' \
		"$btf_firmware" "$btf_release" "$btf_target" "$btf_kernel"
	run_compatibility_check "$stage/$btf_asset" || return 1
	if ! (
		btf_destination="/usr/lib/debug/boot/vmlinux-$btf_kernel"
		mkdir -p "${btf_destination%/*}" || exit 1
		btf_temporary=$(mktemp "${btf_destination%/*}/.nailink-btf.XXXXXX") || exit 1
		trap 'rm -f "$btf_temporary"' EXIT
		cp "$stage/$btf_asset" "$btf_temporary" && chmod 644 "$btf_temporary" &&
			ln -T "$btf_temporary" "$btf_destination"
	); then
		fail 'Cannot install the verified kernel BTF without replacing an existing file.'
	fi
	run_compatibility_check
}
repair_missing_btf() {
	only_missing_btf || return 1
	btf_kernel=$(uname -r)
	repair_btf_from_feed || { only_missing_btf && repair_btf_from_release; }
}
if ! run_compatibility_check; then
	if ! repair_missing_btf; then
		cat "$stage/compatibility.json"
		if jsonfilter -i "$stage/compatibility.json" -e '@.checks[*].code' | grep -qx btf_missing; then
			fail "内核 $(uname -r) 缺少可用 BTF，软件源和 NaiLink 发布包中均未取得匹配文件。请使用提供 BTF 的同目标固件，或安装与当前固件构建匹配的 vmlinux-btf。未安装或替换 NaiLink。"
		fi
		fail 'Compatibility check failed. No NaiLink packages or network settings were changed.'
	fi
fi
cat "$stage/compatibility.json"
[ "$mode" != check ] || exit 0

plugin=$(record "$format" all luci-app-daed-router) || fail 'Manifest has no unique LuCI package.'
version=$(printf '%s\n' "$runtime" | cut -f6)
if [ "$version" != "$(printf '%s\n' "$plugin" | cut -f6)" ] || \
	[ "$version" != "$(printf '%s\n' "$support" | cut -f6)" ]; then fail 'Runtime, LuCI and checker versions do not match.'; fi
runtime_file=$(printf '%s\n' "$runtime" | cut -f4)
plugin_file=$(printf '%s\n' "$plugin" | cut -f4)
case "$runtime_file:$plugin_file" in *.$format:*.$format) ;; *) fail 'Package extensions do not match the package manager.' ;; esac

managed=0
if [ "$action" = reinstall ]; then
	printf 'NaiLink: Fresh reinstall requested. Existing NaiLink will be backed up, removed and reset.\n'
elif installed daed-router; then
	[ -r /usr/share/daed-router/version ] || fail 'Managed runtime marker is missing; repair the existing installation first.'
	managed=1
elif [ -e /usr/bin/daed ] || [ -e /etc/config/daed ] || [ -e /etc/init.d/daed ] || [ -d /etc/daed ]; then
	fail 'An existing unmanaged NaiLink installation was found. Back it up and migrate explicitly; it will not be overwritten.'
fi
if [ -n "$first_core" ] && [ "$managed" = 1 ]; then
	if [ -f "$first_core_marker" ] && [ ! -L "$first_core_marker" ] &&
	   [ "$(cat "$first_core_marker")" = "$first_core" ] &&
	   [ "$(cat /usr/share/daed-router/version)" = "$version-1" ] &&
	   [ ! -e /etc/daed/wing.db ] &&
	   ! pidof daed >/dev/null 2>&1; then
		resume_first_core=1
		managed=0
	else
		fail 'The first-install core choice cannot replace an existing configuration. Use the core selector in LuCI.'
	fi
elif [ -z "$first_core" ] && [ "$managed" = 1 ] && [ -e "$first_core_marker" ]; then
	fail 'A first-install core is pending. Repeat the original core choice to finish installation.'
fi
if [ "$update_only" = 1 ]; then
	[ "$managed" = 1 ] || fail 'Existing managed install required for online update; no fresh installation was performed.'
	online_current=$(cat /usr/share/daed-router/version)
	online_current=${online_current%%-*}
	awk -v target="$version" -v current="$online_current" 'BEGIN {
		if (target !~ /^[0-9]+\.[0-9]+\.[0-9]+$/ || current !~ /^[0-9]+\.[0-9]+\.[0-9]+$/) exit 1;
		split(target,a,"."); split(current,b,".");
		for (i=1;i<=3;i++) {if(a[i]+0>b[i]+0)exit 0;if(a[i]+0<b[i]+0)exit 1;}
	}' || fail 'Online update refused: installed version changed or downgrade requested. Check again.'
fi
if [ "$action" != reinstall ] && { installed daed || installed luci-app-daed; }; then fail 'Another NaiLink package is installed; use --reinstall for a backed-up fresh installation.'; fi
new_runtime_bytes=$(record_size "$runtime" "$stage" "$asset_dir") || fail 'Invalid runtime download size.'
new_plugin_bytes=$(record_size "$plugin" "$stage" "$asset_dir") || fail 'Invalid LuCI download size.'
old_runtime_bytes=0
old_plugin_bytes=0
if [ "$managed" = 1 ] && [ "$mode" != dry-run ]; then
	prepare_rollback_manifest
	old_runtime_bytes=$(record_size "$rollback_runtime_row" "$rollback_dir" "$rollback_assets") || fail 'Invalid rollback runtime download size.'
	old_plugin_bytes=$(record_size "$rollback_plugin_row" "$rollback_dir" "$rollback_assets") || fail 'Invalid rollback LuCI download size.'
fi
core_bytes=0
if [ "$local_cores" = 1 ] && [ -n "$first_core" ]; then
	core_name="$first_core-$probe_cpu.tar.gz"
	core_dir="$asset_dir/cores"
	if [ ! -f "$core_dir/$core_name" ] || [ -L "$core_dir/$core_name" ]; then
		fail 'Missing bundled optional core.'
	fi
	core_bytes=$(wc -c < "$core_dir/$core_name")
	if [ "$core_bytes" -le 0 ] || [ "$core_bytes" -gt 134217728 ]; then
		fail 'Invalid bundled optional core size.'
	fi
fi
check_staging_space "$((new_runtime_bytes + new_plugin_bytes + old_runtime_bytes + old_plugin_bytes + core_bytes))"
if [ "$core_bytes" -gt 0 ]; then
	core_hash=$(awk -v file="$core_name" '$2 == file {hash=$1; count++} END {if (count!=1) exit 1; print hash}' "$core_dir/SHA256SUMS") ||
		fail 'Missing bundled optional core checksum.'
	printf '%s\n' "$core_hash" | grep -Eq '^[a-f0-9]{64}$' || fail 'Invalid bundled optional core checksum.'
	local_core_archive="$stage/$core_name"
	cp "$core_dir/$core_name" "$local_core_archive" || fail 'Cannot stage bundled optional core.'
	(cd "$stage" && printf '%s  %s\n' "$core_hash" "$core_name" | sha256sum -c - >/dev/null) || fail 'Bundled optional core checksum mismatch.'
fi
verify_record "$runtime"
verify_record "$plugin"
printf 'NaiLink: %s / %s / %s, release %s\n' "$machine" "$format" "$selected_arch" "$version"
case "$probe_cpu" in armv7|mips|mipsle)
	printf 'NaiLink: 32 位版本仅为实验构建；已测常见内核无法加载必需的 BPF 回调。最小内核探针通过后，仍需完整透明代理和长期运行验证。\n' ;;
esac

# Native package managers resolve kmods against the router's own feeds/kernel ABI.
# Never force dependencies or add a feed for a different firmware.
apk_offline=0
if [ "$format" = apk ] && apk add --no-network --simulate --allow-untrusted "$stage/$runtime_file" "$stage/$plugin_file" >"$stage/preflight.log" 2>&1; then
	# Installed/cached dependencies need no feed refresh or late network access.
	# A new dependency still takes the normal firmware-feed path below.
	apk_offline=1
	cat "$stage/preflight.log"
fi
if [ "$mode" != dry-run ] && [ "$apk_offline" = 0 ]; then
	if [ "$format" = apk ]; then
		apk update || fail 'Firmware package feed refresh failed. Existing service/data were not changed.'
	else
		opkg update || fail 'Firmware package feed refresh failed. Existing service/data were not changed.'
	fi
fi
# APK resolves architecture and dependencies before stopping/uninstalling NaiLink.
# --simulate opens the database read-only and uses existing index caches.
# Do not add --no-network: APK would mask uncached packages in HTTP(S) feeds.
if [ "$format" = apk ] && [ "$apk_offline" = 0 ]; then
	apk add --simulate --allow-untrusted "$stage/$runtime_file" "$stage/$plugin_file" || fail 'Package preflight failed. NaiLink was not stopped or uninstalled. Check firmware feeds/dependencies; dry runs require cached indexes.'
fi
[ "$mode" != dry-run ] || { printf 'NaiLink: Dry run passed; no packages, configuration or services changed.\n'; exit 0; }
if [ "$managed" = 1 ]; then
	[ -n "$prepare_deadline" ] || prepare_deadline=$(($(download_clock) + prepare_timeout))
	prepare_rollback
fi
if [ -n "$prepare_deadline" ] && [ "$(download_clock)" -ge "$prepare_deadline" ]; then
	fail 'Update preparation timed out. Existing service/data were not changed.'
fi
if [ "$managed" = 1 ]; then
	prepare_backup
	check_upgrade_space
fi
if [ -n "$prepare_deadline" ] && [ "$(download_clock)" -ge "$prepare_deadline" ]; then
	fail 'Update preparation timed out. Existing service/data were not changed.'
fi
if [ "$action" = reinstall ]; then uninstall_daed; stopped=1; fi
was_running=0
was_autostart=0
boot_after_install=1
if [ "$managed" = 1 ]; then
	/etc/init.d/daed enabled >/dev/null 2>&1 && was_autostart=1
	# Keep the original value for rollback. Only these releases disabled the
	# boot link on every fresh install while leaving the service enabled.
	boot_after_install=$was_autostart
	case "$previous_version" in
	0.6.9[567]-*)
		if [ "$(uci -q get daed.main.enabled)" = 1 ] && version_at_least "$version" "${previous_version%-*}"; then
			boot_after_install=1
		fi ;;
	esac
	if pidof daed >/dev/null 2>&1; then was_running=1; fi
	recoverable=1
	stopped=1
	/etc/init.d/daed stop || fail 'Cannot stop existing service for a consistent backup.'
	waited=0
	while pidof daed >/dev/null 2>&1; do
		[ "$waited" -lt 35 ] || fail 'NaiLink is still running; database backup was not attempted.'
		sleep 1; waited=$((waited + 1))
	done
	backup="$backup_dir/$(date -u +%Y%m%dT%H%M%SZ)-$$.tar.gz"
	write_configuration_backup "$backup" "$rules_archive" etc/config/daed usr/share/daed-router/version || fail 'Cannot back up existing data: configuration archive could not be verified.'
	backup_verified=1
fi
if [ "$resume_first_core" = 0 ]; then
	packages_changed=1
	if [ "$format" = apk ]; then
		# Local release packages are unsigned; this flag is scoped to this transaction.
		if [ "$apk_offline" = 1 ]; then
			apk add --no-network --allow-untrusted "$stage/$runtime_file" "$stage/$plugin_file"
		else
			apk add --allow-untrusted "$stage/$runtime_file" "$stage/$plugin_file"
		fi
	else
		opkg install "$stage/$runtime_file" "$stage/$plugin_file"
	fi
fi
if ! installed daed-router || ! installed luci-app-daed-router; then fail 'Native packages were not both installed.'; fi
# Native solvers can skip postinst for the same version. Verify the CGI
# response before starting services, while the previous version can roll back.
# Explicit historical releases through 0.6.96 have a regular executable and
# no recovery files. Keep their original checks without executing new hooks.
if [ "$explicit_release" = 1 ] && version_at_least 0.6.96 "$version" &&
	[ -f /usr/libexec/daed/luci-proxy ] && [ ! -L /usr/libexec/daed/luci-proxy ] &&
	[ ! -e /usr/libexec/daed/luci-proxy.bin ] && [ ! -e /usr/libexec/daed/repair-gateway ]; then
	printf 'NaiLink: 旧版安装包沿用原有的网页网关检查。\n'
else
	recover_gateway_files || fail '无法从已校验的安装包恢复网页网关文件。'
	/bin/sh /usr/libexec/daed/repair-gateway || fail '网页网关自动修复失败，未通过授权入口验证。'
fi
if [ ! -x /usr/bin/daed ] || [ ! -x /usr/libexec/daed/check ] || \
	[ ! -x /usr/libexec/daed/luci-proxy ] || [ ! -x /www/cgi-bin/daed-router ]; then fail 'Installed runtime or LuCI gateway is incomplete.'; fi
for asset in geosite.dat geoip.dat; do
	if [ ! -s "/etc/daed/$asset" ] && [ ! -s "/usr/local/share/daed/$asset" ] && [ ! -s "/usr/share/daed/$asset" ]; then
		fail "Installed rule data is unavailable: $asset. Repair the firmware's v2ray-geosite/v2ray-geoip packages and daed-router search-path links."
	fi
done
if [ -n "$first_core" ]; then
	if [ "$resume_first_core" = 0 ]; then
		mkdir -p /etc/daed
		printf '%s\n' "$first_core" > "$first_core_marker"
	fi
	case "$first_core" in sing-box) first_core_action=first_install_singbox ;; mihomo) first_core_action=first_install_mihomo ;; esac
	result=$(NAILINK_FIRST_CORE_ARCHIVE="$local_core_archive" /usr/libexec/daed/luci-proxy --maintenance "$first_core_action" --maintenance-job "$first_core_mode") ||
		fail 'Cannot start first-install core preparation.'
	if [ "$(printf '%s' "$result" | jsonfilter -e '@.success')" != true ]; then
		code=$(printf '%s' "$result" | jsonfilter -e '@.code') || code=unknown
		fail "Cannot prepare $first_core ($code). Packages are installed with the service disabled. Repeat the same core choice to retry."
	fi
	rm -f "$first_core_marker"
fi
# The init link controls the management service only. The daemon restores
# the saved proxy state itself, including a user-requested stop.
if [ "$boot_after_install" = 1 ]; then
	if ! /etc/init.d/daed enable || ! /etc/init.d/daed enabled >/dev/null 2>&1; then
		fail '无法设置 NaiLink 管理服务开机启动项，请检查 /etc/rc.d。'
	fi
else
	/etc/init.d/daed disable
fi
if [ "$managed" = 0 ]; then
	uci set daed.main.enabled=1
	uci commit daed
	was_running=1
fi
/etc/init.d/rpcd reload
if [ "$was_running" = 1 ]; then
	/etc/init.d/daed start
	listen=$(/usr/libexec/daed/check --listen) || fail 'Installed listen address is invalid.'
	wait_management_http "$listen" || { /etc/init.d/daed stop; fail 'Management HTTP did not become ready. Check Services > NaiLink > Logs.'; }
	# Management HTTP does not imply that restored domain routes, listeners and
	# the DNS upstream are ready. Keep the new service running if WAN/DNS is
	# still recovering: a readiness warning must not undo a successful upgrade.
	stopped=0
	waited=0
	ready=0
	phase=unavailable
	while [ "$waited" -lt 20 ]; do
		status=$(uclient-fetch -q -T 2 -O - "http://$listen/health/ready" 2>/dev/null) || status='{}'
		phase=$(printf '%s' "$status" | jsonfilter -e '@.phase' 2>/dev/null) || phase=unavailable
		if [ "$(printf '%s' "$status" | jsonfilter -e '@.ready' 2>/dev/null)" = true ]; then ready=1; break; fi
		sleep 1; waited=$((waited + 1))
	done
	if [ "$ready" = 1 ]; then
		if [ "$phase" = inactive ]; then
			printf 'NaiLink: 管理界面已就绪；尚未启用代理配置。\n'
		else
			printf 'NaiLink: 透明代理监听、DNS 上游初始化及缓存路由恢复已就绪；这不代表每个节点或网站均可访问。\n'
		fi
	else
		case "$phase" in ''|*[!a-z_]* ) phase=unavailable ;; esac
		printf 'NaiLink: 更新已安装，代理仍在恢复（%s）。服务继续运行，节点和配置已保留；请查看运行日志或执行 nailink --check-network。\n' "$phase" >&2
	fi
fi
stopped=0
if [ "$boot_after_install" = 1 ] && [ "$was_autostart" = 0 ]; then
	printf 'NaiLink: 管理服务已设为开机自启。重启后沿用上次保存的代理开关状态。\n'
fi
printf 'NaiLink: Installed. Refresh LuCI and open Services > NaiLink. Management readiness does not prove LAN proxy traffic.\n'
[ -z "$backup" ] || printf 'NaiLink: Configuration backup (contains secrets): %s\n' "$backup"
[ -z "$rules_archive" ] || printf 'NaiLink: Managed rule backup: %s (reference: %s.rules)\n' "$rules_archive" "$backup"
