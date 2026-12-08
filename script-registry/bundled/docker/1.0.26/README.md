# Docker Engine 29.10.1 安全组件候选

组件包1.0.26使用项目安全SDK r5：Docker29.10.1、containerd2.4.3、runc1.6.0、静态libseccomp2.6.2和libpathrs0.2.7，并固定修复后的Go与Rust依赖。它是基于官方源码的项目构建，不是原始Docker静态归档。

安装/升级只接管已有受管29.8.0或29.10.1，拒绝隐式接管第三方运行时、跨主版本迁移或降级。安装与恢复必须携带原始ONEINSTACK_TASK_ID；单独verify通过后才消费恢复点。恢复仅恢复控制面，不复制或回退Docker/containerd持久化数据；卸载保留数据、配置和当前受管unit记录，不自动激活历史漏洞版本。

离线入口为scripts/build-offline-bundle.sh，必须在真实目标系统/架构上提供固定SDK及完整原生依赖闭包。执行时校验Panel绑定的Bundle ID/digest、完整清单、原生包架构和SDK全部八个二进制；只使用本地依赖仓库。SUSE新离线路径在完成原生仓库/签名验收前明确拒绝。SELinux/AppArmor不被关闭，数据目录和父目录权限不被统一放开。

本地SDK可复现构建和单个Linux主机通过，不代表所有Manifest组合已通过。真实组件生命周期、旧版升级、离线断网、Panel任务以及剩余系统/架构验收见本任务独立记录；最终统一冻结与发布前仍须完成必要门禁。
