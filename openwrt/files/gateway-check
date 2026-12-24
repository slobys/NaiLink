#!/bin/sh
# Read-only LuCI gateway diagnosis. No login, cookies, redirects or service changes.
set +x
set -f

file_state() {
	if [ ! -e "$1" ]; then echo missing
	elif [ ! -f "$1" ] || [ ! -s "$1" ]; then echo invalid
	elif [ ! -x "$1" ]; then echo not_executable
	else echo executable; fi
}

version=$(cat /usr/share/daed-router/version 2>/dev/null)
case "$version" in ''|*[!0-9.-]*) version=unknown ;; esac
printf 'NaiLink=%s\n' "$version"
entry=$(file_state /www/cgi-bin/daed-router)
backend=$(file_state /usr/libexec/daed/luci-proxy)
printf 'cgi=%s luci_proxy=%s\n' "$entry" "$backend"
for name in uhttpd nginx; do
	if pidof "$name" >/dev/null 2>&1; then echo "$name=running"; fi
done

# Report only the shape of the configuration. Never print listener addresses.
home=$(uci -q get uhttpd.main.home 2>/dev/null)
prefix=$(uci -q get uhttpd.main.cgi_prefix 2>/dev/null)
case "$home" in /www|/www/) home=standard ;; '') home='unset' ;; *) home=custom ;; esac
case "$prefix" in /cgi-bin|/cgi-bin/) prefix=standard ;; '') prefix='unset' ;; *) prefix=custom ;; esac
printf 'uhttpd_main_home=%s cgi_prefix=%s\n' "$home" "$prefix"
if [ "$entry:$backend" != executable:executable ]; then
	echo '检查上面标出的文件或权限。请保留配置，先不要卸载。'
	exit 1
fi

probe() {
	scheme=$1
	for listener in $(uci -q get "uhttpd.main.listen_$scheme" 2>/dev/null); do
		case "$listener" in
			0.0.0.0:*|127.0.0.1:*) port=${listener##*:} ;;
			*:*) continue ;;
			*) port=$listener ;;
		esac
		case "$port" in ''|*[!0-9]*|??????*) continue ;; esac
		if [ "$port" -le 0 ] || [ "$port" -gt 65535 ]; then continue; fi
		origin="$scheme://127.0.0.1:$port"
		# Self-signed HTTPS is common. Only send an empty object to loopback.
		reply=$(curl -q -s --noproxy '*' --max-time 4 --max-filesize 4096 --insecure \
			-H "Origin: $origin" -H 'Content-Type: application/json' --data '{}' \
			-w '\n%{http_code}' "$origin/cgi-bin/daed-router/session" 2>/dev/null) || {
			echo "local_$scheme=unavailable"
			return 1
		}
		status=$(printf '%s\n' "$reply" | tail -n 1)
		case "$status" in [1-5][0-9][0-9]) ;; *) status=unknown ;; esac
		if [ "$status" = 401 ] && [ "$(printf '%s\n' "$reply" | sed '$d' | jsonfilter -e '@.code' 2>/dev/null)" = session_expired ]; then
			echo "local_$scheme=401 session_expired"
			return 0
		fi
		echo "local_$scheme=$status unconfirmed"
		return 1
	done
	echo "local_$scheme=no_matching_listener"
	return 1
}

if ! command -v curl >/dev/null 2>&1; then
	echo 'local_probe=skipped (curl unavailable)'
elif probe http || probe https; then
	echo '本机网关已响应空会话。请用局域网 IP 登录 LuCI，对比原访问入口。'
	exit 0
fi
echo '尚未验证网关。请核对 LuCI 所用网页服务和 /cgi-bin/daed-router/ 路径。'
exit 2
