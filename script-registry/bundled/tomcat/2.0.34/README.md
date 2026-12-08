# Apache Tomcat 2.0.34

该组件使用独立的 Tomcat 生命周期脚本，不调用历史 OneinStack Java/Tomcat 安装器。

- 新安装和升级使用 Tomcat 9.0.124、10.1.62、11.0.29，固定 Temurin JDK 17.0.21.1+2。Tomcat 7/8.5 已停止安全维护，仅保留历史版本的维护入口。
- 升级保持现有 Tomcat 分支并拒绝降级，Java EE/Jakarta 应用迁移需要单独安排。
- 集群配置拒绝仍不安全的 EncryptInterceptor；安全 Tribes Channel 必须明确配置 `pskProtocol="TLSv1.2"`，等待官方后续 TLS-PSK 修复版本后再评估 TLS 1.3。
- 在线模式只下载 Manifest 中声明的固定归档并校验 SHA-256。
- 离线模式只读取 Bundle 中的脚本、归档和目标系统依赖，不刷新仓库，也不会网络回退。
- 归档 JDK 的动态库目录由受管 ldconfig 配置和 systemd 环境同时注入，避免 `libjli.so` 无法装载。
- 安装时统一修正 JDK 文件权限，确保受管 `tomcat` 用户可以读取 Java 动态库和运行时文件。
- 启动前以受管 `tomcat` 用户执行 Java 预检，并对受限 `/data` 父目录只增加最小 `--x` ACL；失败回滚和卸载只移除本组件写入且未被外部修改的 ACL。
- SELinux 启用时使用系统 `restorecon` 恢复 Tomcat、JDK、unit 和动态库配置的标准上下文，避免从状态目录移动制品后保留错误标签。
- Tomcat 程序文件由 root 管理并设为只读可读，`bin` 脚本保持可执行，确保运行用户能够加载全部 JAR。
- 程序目录为 `/usr/local/tomcat`，配置、应用和状态目录为 `/data/tomcat`。
- 安装或升级会把旧版遗留的 `/data/tomcat`、受管子目录或 `server.xml` 符号链接复制为组件自有实体目录；外部链接目标保持不变，失败时恢复原链接。
- 安装、升级和回滚会同步保存及恢复 `server.xml`、`setenv.sh`、systemd unit 和安装状态，避免服务失败后留下半更新配置。
- 安装和升级始终校验并替换私有 JDK，同时保留旧 JDK 目录或符号链接用于本次失败恢复；验证提交后回收恢复点，延迟回滚不能覆盖已成功的运行时。
- 离线 apt/dnf/yum 从 Bundle 的本地仓库解析缺少的必要依赖，保留已满足依赖的系统包；RPM 使用系统已信任的发行版签名，不能绕过签名校验强制安装。
- 卸载先确认受管服务已停止且主进程退出；停服或禁用失败时保留程序、私有 JDK、配置及应用数据。
- 配置更新和失败恢复保留既有文件属主、权限、ACL、扩展属性及启用 SELinux 时的安全上下文；候选文件保留新内容的修改时间。
- JVM 正常退出码 143 按正常停止处理；卸载仅在确认受管主进程退出后清理该已停止单元的失败标记。
- 默认卸载保留 `/data/tomcat`；删除数据必须显式传入 `UNINSTALL_CONFIRM_DATA_DELETION=true`。

离线 Bundle 使用：

```text
scripts/build-offline-bundle.sh OUTPUT SOFTWARE_VERSION OS_ID OS_VERSION ARCH SOURCE_DIR PACKAGE_DIR
```

Bundle 应由与目标系统、版本、架构一致的 Linux 主机生成，`PACKAGE_DIR` 只放该平台依赖闭包。RPM 构建主机需要 `createrepo_c`；输出必须是全新、不与输入重叠的规范化目录，不能覆盖既有 Bundle。
