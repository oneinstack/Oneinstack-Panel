# Tengine local qualification candidate

Package version: 1.0.29. Software version: 3.2.0. Channel: stable.

The upstream stable 3.2.0 release was published on December 5, 2026. Its
annotated tag resolves to commit 42db46458e57000ba51a2bb85e18b81a052cd092,
whose bundled nginx core is 1.31.10. This package pins that exact source.
The basic source adapter uses distribution OpenSSL, not the optional static
Tongsuo/xquic full-feature release packages. Native TLS linkage and each target
host lifecycle must pass before this component candidate is distributed.
Old3.1.0 is maintenance-only. No runtime downgrade or major-version migration.
Complete target-host lifecycle and actual Panel task qualification remain required.

This package builds Tengine from the fixed source archive below and installs
the native Tengine executable, configuration, and PID paths:

- binary: /usr/local/tengine/sbin/tengine
- main configuration: /usr/local/tengine/conf/tengine.conf
- PID: /usr/local/tengine/logs/tengine.pid

Source URL: https://codeload.github.com/alibaba/tengine/tar.gz/42db46458e57000ba51a2bb85e18b81a052cd092
Source SHA-256: aaaa4f0354e8c473f023b896b641e041dec81c2266b0d39b5b784b103211b972

## Installation modes

- Center/online mode downloads the fixed source archive and installs declared
  build dependencies through apt, dnf, yum, or zypper.
- Fully offline mode requires an exact Bundle for the host OS, version, and
  architecture. It verifies files.sha256 and installs only local packages;
  repository refresh, upstream download, and network fallback are disabled.
- If a managed web or log root has a restricted parent directory, installation
  grants only the Tengine worker user traverse access through a POSIX ACL. It
  does not recursively relax parent or managed-directory permissions.

## Parameters

Install parameters include SOFTWARE_VERSION=3.2.0, TENGINE_PORT=80,
PHP_FPM_SOCKET=/dev/shm/php-cgi.sock, INSTALL_DIR, WEB_ROOT, LOG_DIR,
WEB_VHOST_ROOT, RUN_USER, and RUN_GROUP. Runtime configuration exposes worker
processes/connections, keepalive timeout, request body size, listener port,
paths, and runtime ownership through configGet/configApply.

If phpMyAdmin is detected without an active PHP-FPM service and socket, the
installation remains successful and emits TENGINE_PHPMYADMIN_INTEGRATION_PENDING;
phpMyAdmin access is not claimed as verified.

The matrix is a compatibility declaration. Each listed OS and architecture
still requires real-host online and offline acceptance before it is certified.
