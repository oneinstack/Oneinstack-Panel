#!/usr/bin/env bash
# shellcheck source=common.sh
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root; validate_inputs; validate_openresty_transaction_owner; ensure_install_port_available; ensure_account
require_openresty_configuration_metadata_support
ensure_php_socket_access "${run_user}" "${run_group}"
emit_progress 10 prepare_directories "正在创建 OpenResty 配置目录"
install -d -m 0755 -- "${install_dir}/nginx/conf/conf.d"
if [[ -e "${web_vhost_root}" || -L "${web_vhost_root}" ]]; then
  [[ -d "${web_vhost_root}" && ! -L "${web_vhost_root}" ]] || die "OPENRESTY_CONFIG_PATH_UNSAFE: virtual-host root must be a real directory."
else install -d -m 0755 -- "${web_vhost_root}"; fi
normalize_runtime_permissions
emit_progress 30 write_config "正在写入 OpenResty 主配置"
if [[ -f "${rollback_dir}/install/nginx/conf/nginx.conf" ]]; then
  copy_openresty_configuration_tree "${rollback_dir}/install/nginx/conf" "${install_dir}/nginx/conf"
else
cat >"${install_dir}/nginx/conf/nginx.conf" <<EOF
user ${run_user} ${run_group};
worker_processes auto;
pid logs/nginx.pid;
error_log ${log_dir}/openresty-error.log warn;
events { worker_connections 4096; use epoll; multi_accept on; }
http {
    include mime.types;
    default_type application/octet-stream;
    log_format main '\$remote_addr - \$remote_user [\$time_local] "\$request" \$status \$body_bytes_sent "\$http_referer" "\$http_user_agent"';
    access_log ${log_dir}/openresty-access.log main;
    sendfile on;
    tcp_nopush on;
    keepalive_timeout 65;
    server_tokens off;
    gzip on;
    include conf.d/*.conf;
	    include ${web_vhost_root}/*.conf;
}
EOF
fi
ensure_openresty_managed_includes
emit_progress 50 write_site_config "正在写入默认站点配置"
default_site_config="${install_dir}/nginx/conf/conf.d/default.conf"
if [[ ! -f "${default_site_config}" ]]; then
cat >"${default_site_config}" <<EOF
server {
    listen ${openresty_port} default_server;
    server_name _;
    root ${web_root}/default;
    index index.html index.htm index.php;
    location / { try_files \$uri \$uri/ =404; }
    location ~ \\.php\$ {
        include fastcgi_params;
        fastcgi_param SCRIPT_FILENAME \$document_root\$fastcgi_script_name;
        fastcgi_pass unix:${php_fpm_socket};
    }
}
EOF
fi
migrate_external_openresty_config
latest_removed=""
for candidate in "${state_dir}"/removed/*; do
  [[ -d "${candidate}/install/nginx/conf/conf.d" ]] || continue
  latest_removed="${candidate}"
done
if [[ -n "${latest_removed}" ]]; then
  emit_progress 58 restore_site_config "正在恢复卸载前的网站配置"
  copy_openresty_configuration_tree "${latest_removed}/install/nginx/conf" "${install_dir}/nginx/conf"
fi
ensure_openresty_managed_includes
if [[ -f "${default_site_config}" ]]; then
  socket_candidate="$(mktemp "${default_site_config}.socket.XXXXXX")"
  sed -E "s|^[[:space:]]*fastcgi_pass[[:space:]]+unix:[^;]+;|        fastcgi_pass unix:${php_fpm_socket};|" \
    "${default_site_config}" >"${socket_candidate}"
  copy_openresty_configuration_file attributes "${default_site_config}" "${socket_candidate}"
  mv -f -- "${socket_candidate}" "${default_site_config}"
fi
existing_web_root="$(sed -nE 's|^[[:space:]]*root[[:space:]]+([^;]+);|\1|p' "${default_site_config}" | head -n1)"
if [[ "${existing_web_root}" =~ ^/data/wwwroot(/default)+$ ]]; then
  emit_progress 60 repair_site_root "正在修复重复的默认站点根目录"
  repaired_site_config="$(mktemp "$(dirname "${default_site_config}")/.oneinstack-openresty-site.XXXXXX")"
  cp -p -- "${default_site_config}" "${repaired_site_config}"
  sed -Ei 's|^[[:space:]]*root[[:space:]]+[^;]+;|    root /data/wwwroot/default;|' "${repaired_site_config}"
  copy_openresty_configuration_file attributes "${default_site_config}" "${repaired_site_config}"
  mv -f -- "${repaired_site_config}" "${default_site_config}"
fi
reconcile_default_site_port
if [[ ! -f "${web_root}/default/index.html" ]]; then
  [[ ! -L "${web_root}/default/index.html" ]] || die "OpenResty default index must not be a symbolic link."
  printf '%s\n' '<!doctype html><meta charset="utf-8"><title>Oneinstack Panel</title><h1>It works.</h1>' >"${web_root}/default/index.html"
  chown "${run_user}:${run_group}" "${web_root}/default/index.html"
fi
ensure_runtime_file_read "${run_user}" "${web_root}/default/index.html" "OpenResty default index"
emit_progress 65 write_service "正在写入 OpenResty systemd 服务"
service_pid_file="${install_dir}/nginx/logs/nginx.pid"
if [[ "${component_id}" == openresty ]]; then
  config_dump="$("${openresty_binary}" -T)"
  configured_pid="$(printf '%s\n' "${config_dump}" | sed -nE 's|^[[:space:]]*pid[[:space:]]+([^;]+);.*$|\1|p')"
  if [[ -n "${configured_pid}" ]]; then
    configured_pid="${configured_pid#\"}"; configured_pid="${configured_pid%\"}"
    configured_pid="${configured_pid#\'}"; configured_pid="${configured_pid%\'}"
    [[ "${configured_pid}" =~ ^[a-zA-Z0-9_./-]+$ ]] || die "OPENRESTY_PID_PATH_UNSUPPORTED: Cannot safely preserve the configured PID path."
    [[ "${configured_pid}" == /* ]] || configured_pid="${install_dir}/nginx/${configured_pid}"
    case "${configured_pid}/" in */../*|*/./*|*//*) die "OPENRESTY_PID_PATH_UNSUPPORTED: PID path must be normalized." ;; esac
    service_pid_file="${configured_pid}"
  fi
fi
cat >"${unit_file}" <<EOF
[Unit]
Description=OpenResty HTTP and reverse proxy server
After=network-online.target
Wants=network-online.target
[Service]
Type=forking
PIDFile=${service_pid_file}
ExecStartPre=${install_dir}/nginx/sbin/nginx -t -q -p ${install_dir}/nginx/ -c ${install_dir}/nginx/conf/nginx.conf
ExecStart=${install_dir}/nginx/sbin/nginx -p ${install_dir}/nginx/ -c ${install_dir}/nginx/conf/nginx.conf
ExecReload=${install_dir}/nginx/sbin/nginx -p ${install_dir}/nginx/ -c ${install_dir}/nginx/conf/nginx.conf -s reload
ExecStop=-${install_dir}/nginx/sbin/nginx -p ${install_dir}/nginx/ -c ${install_dir}/nginx/conf/nginx.conf -s quit
PrivateTmp=true
LimitNOFILE=65535
Restart=on-failure
[Install]
WantedBy=multi-user.target
EOF
emit_progress 80 validate_config "正在校验 OpenResty 配置"
"${install_dir}/nginx/sbin/nginx" -t
emit_progress 90 service_start "正在启动 OpenResty 服务"
if systemd_available; then
  systemctl daemon-reload
  systemctl stop "${service_name}.service" 2>/dev/null || true
  systemctl disable "${service_name}.service" 2>/dev/null || true
  if legacy_openresty_service_matches; then
    systemctl stop "${legacy_service_name}.service" 2>/dev/null || true
    systemctl disable "${legacy_service_name}.service" 2>/dev/null || true
  elif systemctl is-active --quiet "${legacy_service_name}.service"; then
    systemctl stop "${legacy_service_name}.service" 2>/dev/null || true
  fi
  adopt_legacy_openresty_enablement
  systemctl enable --now "${service_name}.service"
else
  start_openresty
fi
persist_install_parameters
emit_progress 100 configure_completed "OpenResty 配置和服务部署完成"
echo "OpenResty configuration and service installed."
