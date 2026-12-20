# MaiGo 宿主部署与核验

[发布工作流](../.github/workflows/release.yml) 负责构建、发布和通知。[宿主脚本](../deploy/host) 负责下载校验、切换版本、刷新脚本、同步随包插件、重启与健康检查。以下命令以默认目录和 systemd 服务名为例。

## 目录布局

```
/opt/maigo/
├── app/         实例目录（config data host bots logs plugins media stickers depends-data）
├── releases/    每次发布的产物，保留最近 3 个；滚动构建记为 dev-<短提交>
├── current -> releases/<id>/
├── manager/    稳定的 maigo-manager
├── deploy/      install.sh / deploy.sh / update.sh / ci-trigger.sh / migrate-from-docker.sh / sync_bundled_plugins.sh
├── incoming/    下载或手工投放的发布包
└── maigo.env    环境变量（640 root:maibot，含密钥）
```

`current` 包含 `maigo`、`maigo-manager`、`COMMIT`、`VERSION`、`python_bridge`、`dashboard/dist`、`desktop_pet/presets`、可选 `bundled-plugins` 与 `host-scripts`。`deploy.sh` 把 Manager 写入稳定的 `manager/`，刷新 `host-scripts` 到 `deploy/`，再把随包插件同步到实例 `app/plugins/`，并保留插件配置与数据。systemd 启动稳定 Manager，由 Manager 启动 `current/maigo`。

## 首次安装

托管 Python 插件需要 Python 3.11 或更新版本及 `uv`。将 `uv` 安装到 `maigo.service` 可执行的路径（如 `/usr/local/bin`）。安装脚本创建 `/opt/maigo/.cache/uv`，各次发布共用此缓存。
可以在 `maigo.env` 中设置 `UV_PROJECT_ENVIRONMENT=/opt/maigo/bridge-venv`，让托管 Bridge 在各次发布间复用 Python 环境。该目录需由 `maibot` 用户写入。

```bash
sudo bash deploy/host/install.sh /opt/maigo
sudo vi /opt/maigo/maigo.env          # 填 MAIBOT_SECRET_KEY
# 仅从 Docker 迁移时，先停止原实例并备份，再执行下一行
# sudo bash /opt/maigo/deploy/migrate-from-docker.sh /opt/maigo
sudo /opt/maigo/deploy/update.sh     # 已有滚动发布时安装首个版本
sudo systemctl enable --now maigo
```

## 发布

| 通道 | 触发 | Release tag | 用途 |
| --- | --- | --- | --- |
| 滚动 | push `main` | `rolling-<短提交>`（prerelease，每次新 Release） | 日常迭代，自动部署 |
| 版本 | push `v*` tag | 同名版本标签 | 归档、指定版本部署 |

push `main` 的流程：CI 构建 → 创建 `rolling-<短提交>` → SSH 调 `ci-trigger.sh <提交号>` →
服务器 `update.sh --expect-commit` 定位 `rolling-<提交前7位>`，按宿主架构选择 AMD64 或 ARM64 包。
确认 Release 里的提交匹配后，从 `MAIGO_GH_MIRRORS`（默认 `gh-proxy.com`、`ghfast.top`）下载，
API 提供 digest 时按 SHA-256 校验，再交给 `deploy.sh`。API 缺少摘要时脚本跳过来源校验，下载后生成的本地校验文件只能检查后续文件变化。部署完成后 CI 只保留最新
3 个 `rolling-*` Release，其余连同 tag 删除。

手动触发（无参数时自动取最新的 `rolling-*`）：

```bash
sudo /opt/maigo/deploy/update.sh --dry-run   # 只看是否可更新
sudo /opt/maigo/deploy/update.sh             # 立即拉取最新滚动构建并部署
sudo MAIGO_RELEASE=rolling-abc1234 /opt/maigo/deploy/update.sh   # 指定某次滚动构建
sudo MAIGO_RELEASE=latest /opt/maigo/deploy/update.sh            # 改跟正式版本 Release
```

离线部署时，把宿主对应的 `maigo-<ver>-linux-amd64.tar.gz` 或
`maigo-<ver>-linux-arm64.tar.gz` 放进 `incoming/`。以 AMD64 为例：

```bash
sudo /opt/maigo/deploy/deploy.sh /opt/maigo/incoming/实际包名.tar.gz
```

## 核验线上版本

推送前记录目标提交完整 SHA，推送后依次核对远端 main、工作流、发布包和运行进程。在宿主机执行以下只读检查。

```sh
cat /opt/maigo/current/COMMIT
systemctl is-active maigo.service
pid=$(systemctl show maigo.service -p MainPID --value)
if [ "$pid" -gt 0 ]; then
  sudo readlink "/proc/$pid/exe"
  sudo test "/proc/$pid/exe" -ef /opt/maigo/current/maigo && echo "运行文件与当前版本一致"
fi
```

确认 COMMIT 与目标 SHA 完全相同、服务处于 active、运行文件与发布文件为同一文件。再检查宿主 `/health`、Manager 进程、目标 Worker 就绪状态和 `NRestarts`。启用[只读快照](ops-snapshot.md)时可交叉核对 revision。若不一致，检查工作流通知、下载摘要、部署日志、健康检查及是否触发回滚。业务验收另行记录。

## 回滚

有可用旧版本时可执行 `sudo /opt/maigo/deploy/deploy.sh --rollback`。健康检查失败时脚本会尝试恢复旧版本。切换二进制不会撤销数据库迁移、插件数据或配置更改。回滚后按同样方法核验实际进程。

切回 Docker 前先停止宿主服务，确认原 Compose 项目、卷、数据时间点和迁移兼容性。保留的旧卷不会自动同步宿主运行期间的写入。
