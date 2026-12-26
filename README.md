# Lossless Block Memory (`lbm`)

0.6.0-rc.2 的项目简报、决策状态、长笔记格式和 0.5.1 混用限制见[项目上下文与小葫芦接入说明](docs/project-context.md)。

> **跨工具、纯文件、零依赖的智能体无损外挂记忆与工作台引擎**（Go 单文件 ~8.5 MB，Windows / macOS / Linux 三端通用）。
>
> 解决多智能体（Antigravity / Codex / Claude Code / OpenCode 等）在长周期任务与海量资料场景下的 **上下文爆炸、设定遗忘、跨工具断片、多机同步冲突** 四大痛点。

---

## 核心特性

* **代码与记忆 100% 解耦**：本仓库只存放工具源码，**不包含任何个人或项目记忆**；你的记忆可以独立存放在任意本地文件夹、网盘同步盘（OneDrive / 坚果云 / iCloud / Syncthing）或单独的私有 Git 仓库中。
* **极轻极速，0 后台烧 Token**：纯 Go 单文件二进制（内置纯 Go Zstd 压缩与纯 Go SQLite FTS5，零 CGO、零常驻服务、零后台 LLM 摘要费）。实测 8,000 份文件 **7x 无损压缩 / 270 ms 建索引 / 2.6 ms 全文检索**。
* **四层通用原语，防遗忘防膨胀**：
  * **置顶铁律（`pins/`）**：纯 Markdown，支持 `always`（每次必带 + Token 预算保护）与 `lookup`（千条大术语表/实体表不占窗口，`recall` 时自动匹配附带）及 `supersedes` 规则迭代；
  * **追加账本（`ledger/`）**：按设备分片的追加式 JSONL（Git 合并 0 冲突），支持任务队列、`depends_on` 依赖调度与跨工具断点接力；
  * **本地派生索引**使用 `.cache/index-v2.sqlite`，与旧版的 `.cache/index.sqlite` 隔离。缓存目录不纳入 Git，同步后可用 `lbm sync` 重建。
  * **无损分块冷存（`packs/`）与资产（`assets/`）**：不可变 `.zstpack` + `.blocks.bin` 毫秒 `pread` 解压、`--link-only` 外链原件零重复拷贝、`unreadable` 防静默漏件、`lbm verify` 纯代码秒抓幻觉引用。
* **多智能体原生无感拦截**：内置 **Antigravity、Codex CLI、Claude Code、OpenCode** 生命周期 Hook/Plugin 适配器（开场自动注入铁律、每轮 2 ms 自动预搜召回、大命令输出超 4 KB 自动无损卸载、回合结束自动脱敏增量归档）。

---

## 一、快速安装（本机一次部署）

### Windows (PowerShell)
```powershell
git clone https://github.com/sxing77/lossless-block-memory.git
cd lossless-block-memory
.\install.ps1 -Rebuild
```

### macOS / Linux
```bash
git clone https://github.com/sxing77/lossless-block-memory.git
cd lossless-block-memory
chmod +x install.sh && ./install.sh
```

安装脚本会自动完成：
1. 编译零依赖单文件 `lbm` 并安装到用户目录加入 `PATH`（Windows 为 `%LOCALAPPDATA%\lbm\lbm.exe`，macOS/Linux 为 `~/.local/bin/lbm`）；
2. 初始化默认个人总脑；
3. 为本机已有的 **Antigravity / Codex / Claude Code / OpenCode** 写入全局无感钩子（写入本机绝对路径，无需重启客户端即可生效）。

> 如只需安装二进制、暂不配置全局 Hook，可加 `-SkipGlobalHooks`（Windows）或 `--skip-global-hooks`（macOS/Linux）。

---

## 二、记忆存储解耦配置（强烈推荐）

`lbm` 支持 **个人总脑（Global Brain）** 和 **项目子脑（Project Brain）** 两层隔离，你可以随时把记忆存到完全独立的文件夹或私有 Git 仓库里，跟当前工具仓库彻底分开。

### 方式 A：新建一个独立的记忆项目 / 私有仓库（推荐用于多台电脑同步）
你可以单独建一个文件夹（或新建一个私有 GitHub/Gitee 仓库、网盘同步文件夹）专门存放记忆：

```bash
# 1. 在指定目录初始化独立记忆库，并自动将其设为当前生效的全局记忆目录
lbm init --global --dir /path/to/my-memory-repo --name my-brain

# 2.（可选）将其初始化为独立私有 Git 仓库用于多机同步
#    目录内已自动生成 .gitignore，会忽略本地派生缓存 .cache/，保证 0 二进制冲突
cd /path/to/my-memory-repo
git init -b main
git remote add origin <你的私有记忆仓库地址>
git add . && git commit -m "init memory vault" && git push -u origin main
```

### 方式 B：指向已有的本地记忆文件夹（换电脑拉完记忆仓库后执行一次）
另一台电脑把你的私有记忆仓库 `git clone` 下来（或网盘同步盘就绪后），只需指向该本地目录即可**立即生效（无需重启智能体）**：

```bash
# 指向已有本地记忆目录（写入 ~/.lbm/config.yaml，立即对所有智能体生效）
lbm config set-global /path/to/my-memory-repo

# 如目录尚未初始化，可顺手加 --init
lbm config set-global /path/to/my-memory-repo --init

# 查看当前指向的本地记忆目录及解析来源
lbm config show
```

> **解析优先级**：环境变量 `LBM_GLOBAL_DIR` > `~/.lbm/config.yaml`（`lbm config set-global` 设置） > 默认 `~/.lbm/global`。
>
> **多机同步零操作**：无论是通过网盘同步盘（OneDrive / 坚果云 / iCloud / Syncthing）同步，还是通过 `lbm sync --pull` / `lbm sync --push` 走私有 Git 仓库同步，只要其他电脑同步过来新的分片文件或压缩包，`lbm` 都会在查询前自动检测变动并毫秒级刷新本地索引。

### 方式 C：多箱联邦挂载（工作脑 + 生活脑物理隔离，检索打通，按目录与业务术语自动分流）
如果你同时需要**个人生活脑**和**公司工作脑**，可以把它们设为两个独立的本地目录，读的时候联邦全打通，写的时候由 Go 内核按工作目录和行业术语自动路由（不依赖底层模型强弱）：

```bash
# 1. 挂载生活脑（设为默认）与工作脑（配好行业术语词表）
lbm config add-vault life /path/to/memory-brain --init --default
lbm config add-vault work /path/to/work-brain --init --keywords "BMS,PCS,MPPT,储能,售电"

# 2. 添加工作目录硬路由（在该目录下所有写入自动进 work 箱）
lbm config add-route "/path/to/work-docs/**" work

# 3. 查看全部已挂载箱子、术语词表与目录路由
lbm config show
```

> 每个箱子内部均按 **4 个固定物理抽屉**（`chat` / `stash` / `notes` / `kb`）分目录封块，互不串扰；`lbm search` 与 `lbm recall` 默认跨所有已挂载箱子联邦查询，加 `--vault life` 或 `--vault work` 可随时隔离。

### 方式 D：为单个业务项目建独立「项目子脑」（团队共享 / 专项隔离）
如果你希望某个具体工作项目（如代码库、千表分级、财务归档、长篇翻译）拥有独立记忆库：

```bash
cd /path/to/your-work-project

# 初始化项目子脑（生成 .lbm/、AGENTS.md、.lbm/SKILL.md）
# 如需同时生成可提交 Git 的便携版多智能体项目级钩子，加上 --with-hooks
# 如为团队共享项目、不想混入个人总脑，加上 --no-inherit
lbm init --name your-work-project --no-inherit --with-hooks
```

---

## 三、常用命令速查

| 命令 | 作用 | 常用示例 |
|---|---|---|
| `lbm config` | 管理多箱联邦挂载、目录路由与业务术语词表 | `lbm config show` / `lbm config add-vault work <dir> --keywords "..."` |
| `lbm init` | 初始化项目子脑或独立全局记忆库 | `lbm init --global --dir <dir>` / `lbm init --with-hooks` |
| `lbm stats` | **可视化终端仪表盘**：4 抽屉分布、高频召回记忆、碎包健康度与 Git 同步状态 | `lbm stats` / `lbm stats --scope global` |
| `lbm ui` | 启动零依赖本地 Web 控制台（仅监听 `127.0.0.1`），支持搜索、阅读原文、晋升 `notes`、逻辑删除 | `lbm ui` / `lbm ui --port 3789` |
| `lbm brief` | 输出置顶铁律 + 进度 + **常驻核心笔记目录（Notes TOC）** + 记忆地图 | `lbm brief` / `lbm brief --project-only` |
| `lbm pin` | 管理置顶铁律（`always` / `lookup` / `supersede`） | `lbm pin add --file 00-rules.md "规则内容"` |
| `lbm ingest` | 幂等导入文本/目录/JSONL/资产（支持 `--ns`、`--replace`、`--supersedes`、`--link-only`） | `lbm ingest --note "新结论" --ns notes --supersedes <旧ref_id>` |
| `lbm stash` | 管道卸载超长命令输出到 `stash` 抽屉，仅回显头尾摘要 + `ref_id` | `cmd \| lbm stash --tag log` |
| `lbm tree` | 按目录/会话层级鸟瞰记忆库结构 | `lbm tree` / `lbm tree --depth 2` |
| `lbm search` | 毫秒级联邦统一检索（抽屉权威 + 时间衰减 + 引用热度 + **中文短语精确加权** + 去重 + 同义词） | `lbm search "MPP" --ns kb` |
| `lbm recall` | 联邦毫秒解压精确原文，支持 `--around` 邻域拼凑及 `--lines`/`--match` 零读放大精准切片 | `lbm recall <ref_id> --match "ERROR" --context 3` |
| `lbm alias` | 零依赖同义词/缩写词表管理（查询与自动召回即时扩展，无需重建索引） | `lbm alias add "储能" "ESS" "BESS"` |
| `lbm digest` | 打包未提炼对话并标出**高频召回对话晋升候选**，供 AI 周期蒸馏为 `notes`/`pins` | `lbm digest --since 7d` / `lbm digest --mark-done` |
| `lbm ledger` | 通用任务账本与跨工具接力（支持 `depends_on`） | `lbm ledger next --limit 15 --with-content` |
| `lbm forget` | 可撤回逻辑删除单条或整抽屉（不直接抹杀物理包） | `lbm forget --ns kb` / `lbm forget <ref_id>` |
| `lbm restore` | 撤回之前的 `forget` 操作 | `lbm restore --ns kb` |
| `lbm move` | 跨抽屉或跨箱安全搬家（自动给原处打墓碑） | `lbm move <ref_id> --to work/notes` |
| `lbm compact` | 按抽屉物理重打包瘦身（支持 `--dedup-content` 去重与 `--prune-stash 30d` 淘汰零引用旧日志） | `lbm compact --dedup-content --prune-stash 30d` |
| `lbm doctor` | 全库冷存 SHA-256 体检（加 `--hooks` 诊断 4 大智能体钩子配置、慢日志并实测召回延迟） | `lbm doctor --hooks` |
| `lbm export` | 导出全库或指定抽屉为明文 JSONL 备份 | `lbm export --ns notes -o backup.jsonl` |
| `lbm grep` | 绕过 FTS5 直接流式解压全包做正则精确扫描 | `lbm grep "MPPT.*功率" --ns kb` |
| `lbm sync` | **无序 0 冲突多机同步**：按设备动态分片、零 `manifest.json` 冲突（`--seal`/`--pull`/`--push`） | `lbm sync --seal --push` |
| `lbm verify` | 纯代码级验真：核验交付文档中的所有 `ref_id` 与文件哈希 | `lbm verify ./report.md` |
| `lbm install-hooks` | 安装/更新智能体无感钩子 | `lbm install-hooks all --global` |

---

## 四、目录结构（记忆文件夹内部）

```text
<你的独立记忆文件夹>/（或 <项目目录>/.lbm/）
├── lbm.yaml          # 仓库配置
├── .gitignore        # 自动忽略 .cache/ 与 local/，防止二进制冲突
├── pins/             # [可同步] 置顶铁律与大术语表（纯 Markdown）
├── ledger/           # [可同步] 按设备分片的追加式任务/决策账本（0 冲突）
├── hot/              # [可同步] 热区未封块原文（满阈值自动封入 packs/）
├── packs/            # [可同步] 不可变 .zstpack + .blocks.bin + manifest.json
├── assets/           # [可同步] 原件（copy 去重或 --link-only 外链）+ 侧车 JSON
└── .cache/           # [忽略同步] 本地派生 SQLite FTS5 索引（随时自动重建）
```

---

## 五、相关文档

* 完整系统架构与协议设计：[DESIGN.md](./DESIGN.md)
* 早期立项调研与分块压缩实测笔记：[docs/RESEARCH.md](./docs/RESEARCH.md)
