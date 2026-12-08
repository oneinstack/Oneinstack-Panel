#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root; require_config_file_attribute_copy; validate_inputs; validate_tengine_transaction_owner; ensure_account
if [[ -d "${rollback_dir}/install/conf" ]]; then
  cp -a -- "${rollback_dir}/install/conf/." "${install_dir}/conf/"
fi
if [[ -e "${rollback_dir}/install/certs" || -L "${rollback_dir}/install/certs" ]]; then
  cp -a -- "${rollback_dir}/install/certs" "${install_dir}/certs"
fi
# A preserved uninstall is a recovery source for the full operator config,
# certificate tree and managed service unit, not just default.conf.
latest_preserved=""
for preserved in "${state_dir}"/removed/*; do
  [[ -d "${preserved}/install/conf" ]] || continue
  latest_preserved="${preserved}"
done
if [[ ! -d "${rollback_dir}/install" && -n "${latest_preserved}" ]]; then
  cp -a -- "${latest_preserved}/install/conf/." "${install_dir}/conf/"
  if [[ -e "${latest_preserved}/install/certs" || -L "${latest_preserved}/install/certs" ]]; then cp -a -- "${latest_preserved}/install/certs" "${install_dir}/certs"; fi
fi
emit_progress 10 prepare_directories "正在创建 Tengine 配置目录"
if [[ -e "${install_dir}/conf/conf.d" || -L "${install_dir}/conf/conf.d" ]]; then
  [[ -d "${install_dir}/conf/conf.d" && ! -L "${install_dir}/conf/conf.d" ]] || die "Tengine configuration directory must be a real directory."
else
  install -d -m 0755 -- "${install_dir}/conf/conf.d"
fi
normalize_runtime_permissions
emit_progress 30 write_config "正在写入 Tengine 主配置"
if [[ ! -d "${rollback_dir}/install" && -n "${latest_preserved}" && -f "${install_dir}/conf/tengine.conf" ]]; then
  : # Full preserved configuration was restored above.
elif [[ -f "${rollback_dir}/install/conf/tengine.conf" ]]; then
  cp -a -- "${rollback_dir}/install/conf/tengine.conf" "${install_dir}/conf/tengine.conf"
elif [[ -f "${rollback_dir}/install/conf/nginx.conf" ]]; then
  legacy_main_config="$(mktemp "${install_dir}/conf/.oneinstack-tengine-legacy.XXXXXX")"
  sed -E 's/nginx\.pid/tengine.pid/g; s/nginx-error\.log/tengine-error.log/g; s/nginx-access\.log/tengine-access.log/g' \
    "${rollback_dir}/install/conf/nginx.conf" >"${legacy_main_config}"
  preserve_config_file_attributes "${rollback_dir}/install/conf/nginx.conf" "${legacy_main_config}"
  mv -f -- "${legacy_main_config}" "${install_dir}/conf/tengine.conf"
  rm -f -- "${legacy_main_config}"
else
cat >"${install_dir}/conf/tengine.conf" <<EOF
user ${run_user} ${run_group};
worker_processes auto;
pid logs/tengine.pid;
error_log ${log_dir}/tengine-error.log warn;
events { worker_connections 4096; use epoll; multi_accept on; }
http {
    include mime.types;
    default_type application/octet-stream;
    log_format main '\$remote_addr - \$remote_user [\$time_local] "\$request" \$status \$body_bytes_sent "\$http_referer" "\$http_user_agent"';
    access_log ${log_dir}/tengine-access.log main;
    sendfile on;
    tcp_nopush on;
    keepalive_timeout 65;
    server_tokens off;
    gzip on;
    include conf.d/*.conf;
}
EOF
fi
if [[ -d "${rollback_dir}/install/conf/conf.d" ]]; then
  emit_progress 45 restore_previous_config "正在恢复升级前的 Tengine 网站配置"
  shopt -s nullglob
  for previous_config in "${rollback_dir}/install/conf/conf.d/"*.conf; do
    [[ -f "${previous_config}" && ! -L "${previous_config}" ]] || continue
    cp -a -- "${previous_config}" "${install_dir}/conf/conf.d/$(basename -- "${previous_config}")"
  done
  shopt -u nullglob
fi
emit_progress 50 write_site_config "正在写入默认站点配置"
default_site_config="${install_dir}/conf/conf.d/default.conf"
if [[ ! -f "${default_site_config}" ]]; then
cat >"${default_site_config}" <<EOF
server {
    listen ${tengine_port} default_server;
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
migrate_external_tengine_config
latest_removed=""
for candidate in "${state_dir}"/removed/*; do
  [[ -d "${candidate}/install/conf/conf.d" ]] || continue
  latest_removed="${candidate}"
done
if [[ -n "${latest_removed}" ]]; then
  emit_progress 58 restore_site_config "正在恢复卸载前的网站配置"
  shopt -s nullglob
  for preserved_config in "${latest_removed}/install/conf/conf.d/"*.conf; do
    [[ -f "${preserved_config}" && ! -L "${preserved_config}" ]] || continue
    cp -a -- "${preserved_config}" "${install_dir}/conf/conf.d/$(basename -- "${preserved_config}")"
  done
  shopt -u nullglob
fi
if [[ -f "${default_site_config}" ]]; then
  socket_candidate="$(mktemp "${default_site_config}.socket.XXXXXX")"
  sed -E "s|^[[:space:]]*fastcgi_pass[[:space:]]+unix:[^;]+;|        fastcgi_pass unix:${php_fpm_socket};|" \
    "${default_site_config}" >"${socket_candidate}"
  chmod --reference="${default_site_config}" "${socket_candidate}"
  chown --reference="${default_site_config}" "${socket_candidate}"
  preserve_config_file_attributes "${default_site_config}" "${socket_candidate}"
  mv -f -- "${socket_candidate}" "${default_site_config}"
fi
existing_web_root="$(sed -nE 's|^[[:space:]]*root[[:space:]]+([^;]+);|\1|p' "${default_site_config}" | head -n1)"
if [[ "${existing_web_root}" =~ ^/data/wwwroot(/default)+$ ]]; then
  emit_progress 60 repair_site_root "正在修复重复的默认站点根目录"
  repaired_site_config="$(mktemp "$(dirname "${default_site_config}")/.oneinstack-tengine-site.XXXXXX")"
  cp -p -- "${default_site_config}" "${repaired_site_config}"
  sed -Ei 's|^[[:space:]]*root[[:space:]]+[^;]+;|    root /data/wwwroot/default;|' "${repaired_site_config}"
  preserve_config_file_attributes "${default_site_config}" "${repaired_site_config}"
  mv -f -- "${repaired_site_config}" "${default_site_config}"
fi
reconcile_default_site_port
if [[ ! -f "${web_root}/default/index.html" ]]; then
  printf '%s\n' '<!doctype html><meta charset="utf-8"><title>Oneinstack Panel</title><h1>It works.</h1>' >"${web_root}/default/index.html"
  chown "${run_user}:${run_group}" "${web_root}/default/index.html"
fi
emit_progress 65 write_service "正在写入 Tengine systemd 服务"
if [[ -f "${rollback_dir}/tengine.service" ]]; then
  cp -a -- "${rollback_dir}/tengine.service" "${unit_file}"
elif [[ ! -d "${rollback_dir}/install" && -n "${latest_preserved}" && -f "${latest_preserved}/tengine.service" ]]; then
  cp -a -- "${latest_preserved}/tengine.service" "${unit_file}"
else
cat >"${unit_file}" <<EOF
[Unit]
Description=Tengine HTTP and reverse proxy server
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
ExecStartPre=${install_dir}/sbin/tengine -t -q -p ${install_dir}/ -c ${install_dir}/conf/tengine.conf
ExecStart=${install_dir}/sbin/tengine -p ${install_dir}/ -c ${install_dir}/conf/tengine.conf -g 'daemon off;'
ExecReload=${install_dir}/sbin/tengine -p ${install_dir}/ -c ${install_dir}/conf/tengine.conf -s reload
KillSignal=SIGQUIT
TimeoutStartSec=30
TimeoutStopSec=30
Restart=on-failure
LimitNOFILE=65535
[Install]
WantedBy=multi-user.target
EOF
fi
emit_progress 80 validate_config "正在校验 Tengine 配置"
"${install_dir}/sbin/tengine" -t
emit_progress 90 service_start "正在启动 Tengine 服务"
if systemd_available; then
  systemctl daemon-reload
  systemctl stop "${service_name}.service" 2>/dev/null || true
  systemctl disable "${service_name}.service" 2>/dev/null || true
  if legacy_tengine_service_matches; then
    systemctl stop "${legacy_service_name}.service" 2>/dev/null || true
    systemctl disable "${legacy_service_name}.service" 2>/dev/null || true
  fi
  adopt_legacy_tengine_enablement
  systemctl enable --now "${service_name}.service"
else
  start_tengine
fi
persist_install_parameters
emit_progress 100 configure_completed "Tengine 配置和服务部署完成"
echo "Tengine configuration and service installed."
