# fmpm v2 — FlmpLinux Transactional Package Manager

严格按 `DESIGN.md` 实现的新一代新手友好、原子事务型 Linux 包管理器（纯 Go 静态单二进制）。

## 核心特性
- **SQLite WAL 单库（`modernc.org/sqlite`）**：支持 `(name, arch)` 联合主键、`multi_arch=same` 同 SHA256 引用计数共享文件、目录引用计数表、`pending_triggers` 队列与事务审计历史。
- **6 阶段原子事务引擎**：`flock` 内核级互斥锁（崩溃自动释放，零残留僵尸锁）+ 同目录暂存 `.fmpm-new.<txid>` 原子 `rename`（根治 `EXDEV`）+ 三方哈希 `.fmnew` 配置合并 + `journal.json` 崩溃回滚/向前收敛 + 声明式 `systemd` 卸载预停服。
- **与 `sysmanager (@sre)` 离线更新协同**：根据 `impact` 与 `offline_policy = "auto"` 自动将桌面高危运行时更新预备为 `offline-plan.json`，在 `@sre` 内配合 `--root /mnt/sysroot apply-offline` 安全落盘。
- **极简镜像管理与安全同步**：`fmpm mirror list|set|add|auto`（并发测速自动排最优）+ `ETag/304` 增量同步 + 纯 Go OpenPGP 验签 + 防回滚 `serial` + `by-hash` 防 CDN 撕裂。
- **内置 i18n 与 MLFS 自举**：内置中/英文翻译表（Go `embed`），原生支持 `--root` 空根装机与 `--db-only` 自举纳管，同时导出纯 Go `pkg/fmpm` 供 `sysmanager` 免 CGO 直连。

## 构建与测试

```bash
# 纯 Go 静态编译（生产/MLFS/@sre）
make build

# 运行单元测试
make test
```
