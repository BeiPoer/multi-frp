---
name: multifrp-push-release
description: >-
  MultiFRP 提交与推送工作流：在提交（commit）并推送（push）代码时，自动检查本次变更是否涉及 Windows 客户端相关代码或构建脚本。
  若涉及客户端改动，推送分支后顺带递增并推送 v* 版本标签，以触发 GitHub Actions 构建并发布带版本号的 MultiFRP-<版本号>-windows-amd64.exe。
  当用户说提交、commit、push、推送代码或发布版本时使用。
---

# MultiFRP 提交与自动打标推送规范

在 MultiFRP 仓库执行提交并推送（commit & push）时，按以下流程操作。

## 1. 判定是否改动到客户端

在提交前或推送前，检查本次待推送变更（包括暂存区、工作区或相对 `origin/main` 的提交：`git diff --name-only origin/main...HEAD` 与 `git status --short`）是否包含以下任一路径：

- `cmd/client/**`
- `internal/control/**`
- `internal/engine/**`
- `build-client.ps1`
- `go.mod`、`go.sum`

命中以上任意路径即视为**有改动到客户端**；如果只改动了 `cmd/server/**`、`tools/frpbuild/**`、`README.md`、`AGENTS.md`、`.agents/**` 等服务端/文档文件，则视为**未改动客户端**。

## 2. 提交并推送分支

1. 使用 `git status --short` 确认待提交文件无误（不误提交临时文件或密钥）。
2. 暂存并提交变更（遵循仓库简洁清晰的提交信息风格）。
3. 推送当前分支到远端（`git push`）。

## 3. 客户端改动时顺带打标签并推送

如果步骤 1 判定**有改动到客户端**（且本次 `HEAD` 尚未打过 `v*` 标签）：

1. 查询现有最新版本标签：
   ```powershell
   git fetch --tags
   git tag --sort=-v:refname | Select-Object -First 5
   ```
2. 按语义化版本规则确定下一个标签（若用户指定了版本号，以用户指定为准）：
   - **新功能 / 向后兼容特性**：递增次版本号（如 `v1.1.0` -> `v1.2.0`）。
   - **修复缺陷 / 构建调整 / 细节优化**：递增修订号（如 `v1.1.0` -> `v1.1.1`）。
   - 若尚无任何标签，从 `v1.0.0` 开始。
3. 在当前 `HEAD` 创建标签并推送：
   ```powershell
   git tag <新标签>
   git push origin <新标签>
   ```
4. 推送 `v*` 标签后，`.github/workflows/publish.yml` 会自动发布同名服务端镜像并构建上传带版本号的 Windows 客户端：`MultiFRP-<新标签>-windows-amd64.exe`。

如果步骤 1 判定**未改动客户端**，仅完成步骤 2 的分支推送即可，不主动打标签（除非用户明确要求）。

## 4. 结果汇报

完成后向用户简洁汇报：
- 提交哈希与提交信息
- 是否检测到客户端改动
- 若已打标签，说明标签名及预计发布的 EXE 名称（`MultiFRP-<版本号>-windows-amd64.exe`）
