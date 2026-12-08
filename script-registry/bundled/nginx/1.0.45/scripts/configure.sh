#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root; validate_inputs; nginx_security_assert_point; nginx_security_trap; ensure_account
nginx_security_restore_removed_unit
ensure_php_socket_access "${run_user}" "${run_group}"
emit_progress 10 prepare_directories "正在创建 Nginx 配置目录"
install -d -m 0755 -- "${install_dir}/conf/conf.d"
normalize_runtime_permissions
emit_progress 30 write_config "正在写入 Nginx 主配置"
if ! nginx_security_preserved_configuration && [[ ! -f "${rollback_dir}/install/conf/nginx.conf" && ! -L "${rollback_dir}/install/conf/nginx.conf" ]]; then
cat >"${install_dir}/conf/nginx.conf" <<EOF
user ${run_user} ${run_group};
worker_processes auto;
pid logs/nginx.pid;
error_log ${log_dir}/nginx-error.log warn;
events { worker_connections 4096; use epoll; multi_accept on; }
http {
    include mime.types;
    default_type application/octet-stream;
    log_format main '\$remote_addr - \$remote_user [\$time_local] "\$request" \$status \$body_bytes_sent "\$http_referer" "\$http_user_agent"';
    access_log ${log_dir}/nginx-access.log main;
    sendfile on;
    tcp_nopush on;
    keepalive_timeout 65;
    server_tokens off;
    gzip on;
    include conf.d/*.conf;
}
EOF
fi
emit_progress 50 write_site_config "正在写入默认站点配置"
default_site_config="${install_dir}/conf/conf.d/default.conf"
if [[ ! -f "${default_site_config}" ]]; then
cat >"${default_site_config}" <<EOF
server {
    listen ${nginx_port} default_server;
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
migrate_external_nginx_config
if [[ -f "${default_site_config}" ]] && { ! nginx_security_preserved_configuration || [[ "${ONEINSTACK_PARAMETER_PHP_FPM_SOCKET_EXPLICIT:-false}" == true ]]; }; then
  socket_candidate="$(mktemp "${default_site_config}.socket.XXXXXX")"
  sed -E "s|^[[:space:]]*fastcgi_pass[[:space:]]+unix:[^;]+;|        fastcgi_pass unix:${php_fpm_socket};|" \
    "${default_site_config}" >"${socket_candidate}"
  chmod --reference="${default_site_config}" "${socket_candidate}"
  chown --reference="${default_site_config}" "${socket_candidate}"
  preserve_config_file_attributes "${default_site_config}" "${socket_candidate}"
  mv -f -- "${socket_candidate}" "${default_site_config}"
fi
existing_web_root="$(sed -nE 's|^[[:space:]]*root[[:space:]]+([^;]+);|\1|p' "${default_site_config}" | head -n1)"
if ! nginx_security_preserved_configuration && [[ "${existing_web_root}" =~ ^/data/wwwroot(/default)+$ ]]; then
  emit_progress 60 repair_site_root "正在修复重复的默认站点根目录"
  repaired_site_config="$(mktemp "$(dirname "${default_site_config}")/.oneinstack-nginx-site.XXXXXX")"
  cp -p -- "${default_site_config}" "${repaired_site_config}"
  sed -Ei 's|^[[:space:]]*root[[:space:]]+[^;]+;|    root /data/wwwroot/default;|' "${repaired_site_config}"
  mv -f -- "${repaired_site_config}" "${default_site_config}"
fi
reconcile_default_site_port
if [[ ! -f "${web_root}/default/index.html" ]]; then
  [[ ! -L "${web_root}/default/index.html" ]] || die "Nginx default index must not be a symbolic link."
  printf '%s\n' '<!doctype html><meta charset="utf-8"><title>Oneinstack Panel</title><h1>It works.</h1>' >"${web_root}/default/index.html"
  chown "${run_user}:${run_group}" "${web_root}/default/index.html"
fi
ensure_runtime_file_read "${run_user}" "${web_root}/default/index.html" "Nginx default index"
emit_progress 65 write_service "正在写入 Nginx systemd 服务"
service_pid_file="${install_dir}/logs/nginx.pid"
if [[ "${component_id}" == nginx ]]; then
  config_dump="$("${nginx_binary}" -T)"
  configured_pid="$(printf '%s\n' "${config_dump}" | sed -nE 's|^[[:space:]]*pid[[:space:]]+([^;]+);.*$|\1|p')"
  if [[ -n "${configured_pid}" ]]; then
    configured_pid="${configured_pid#\"}"; configured_pid="${configured_pid%\"}"
    configured_pid="${configured_pid#\'}"; configured_pid="${configured_pid%\'}"
    [[ "${configured_pid}" =~ ^[a-zA-Z0-9_./-]+$ ]] || die "NGINX_PID_PATH_UNSUPPORTED: Cannot safely preserve the configured PID path."
    [[ "${configured_pid}" == /* ]] || configured_pid="${install_dir}/${configured_pid}"
    case "${configured_pid}/" in */../*|*/./*|*//*) die "NGINX_PID_PATH_UNSUPPORTED: PID path must be normalized." ;; esac
    service_pid_file="${configured_pid}"
  fi
fi
if ! nginx_security_preserve_unit; then
cat >"${unit_file}" <<EOF
[Unit]
Description=The NGINX HTTP and reverse proxy server
After=network-online.target
Wants=network-online.target
[Service]
Type=forking
PIDFile=${service_pid_file}
ExecStartPre=${install_dir}/sbin/nginx -t -q
ExecStart=${install_dir}/sbin/nginx
ExecReload=${install_dir}/sbin/nginx -s reload
ExecStop=-${install_dir}/sbin/nginx -s quit
PrivateTmp=true
NoNewPrivileges=true
LimitNOFILE=65535
Restart=on-failure
[Install]
WantedBy=multi-user.target
EOF
fi
emit_progress 80 validate_config "正在校验 Nginx 配置"
"${install_dir}/sbin/nginx" -t
emit_progress 90 service_start "正在启动 Nginx 服务"
if systemd_available; then
  systemctl daemon-reload
  nginx_security_configure_service
else
  if ! nginx_security_originally_stopped; then start_nginx; fi
fi

persist_install_parameters
nginx_security_after
emit_progress 100 configure_completed "Nginx 配置和服务部署完成"
echo "Nginx configuration and service installed."
