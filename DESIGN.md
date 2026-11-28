# Lossless Block Memory (`lbm`) 架构与协议设计文档

> **定位**：一款**纯文件、存储无关、跨所有 AI 工具**的轻量级无损外挂记忆与工作台引擎（Go 单文件二进制）。
> 既可作为**跨年个人助理的便携大脑**，也可作为**大批量任务（如千表分级、百书整理、团队研发）的跨工具共享记忆底座**。

---

## 一、核心设计原则

1. **CLI 优先，兼容一切 AI 工具**：不绑死某一家客户端的 MCP 协议。内核是跨平台单文件 CLI（`lbm`），配合一份通用的 `SKILL.md` / `AGENTS.md` 引导文件，任何具备终端或文件读写能力的工具（Codex、OpenCode、Antigravity、WorkBuddy、dsh、Cowork、Claude 等）都能即插即用；同时提供可选的 `lbm mcp` 子命令。
2. **纯文件夹即记忆库（存储无关）**：不绑定 Cloudflare R2 或任何云厂商。记忆体就是一个自包含的普通文件夹，可自由放入 **Git、网盘同步盘（OneDrive/坚果云/iCloud/Syncthing）、NAS、个人旧电脑或自有服务器**。
3. **真源与索引分离（Git 同步 0 冲突）**：
   * 同步/进 Git 的只有**纯文本 Markdown（铁律）**、**按设备分片的追加式 JSONL（账本）**、以及**封块后永不修改的不可变 `.zstpack`**；
   * 本地 SQLite FTS5 索引属于派生缓存，放入 `.gitignore`，换设备拉取后通过 `lbm sync` 1 秒自动重建。
4. **通用原语 + 开放插槽（绝不写死业务）**：内核只抽象 4 个通用原语（置顶铁律、无损资料块、资产侧车、通用账本），不内置任何“表分类”或“古籍翻译”的硬编码逻辑；具体场景的结构由用户或 AI 初始化时按需创建。
5. **轻量极速**：Go 语言编写，零外部运行时依赖（纯 Go Zstd + 纯 Go SQLite FTS5），单二进制 ~10 MB，Windows / macOS / Linux 三端一致，CLI 冷启动 < 10 ms。

---

## 二、系统整体架构

```mermaid
flowchart TD
    subgraph Tools["1. 任意 AI 客户端（跨工具无缝接力）"]
        T1["Codex / OpenCode"]
        T2["Antigravity / WorkBuddy"]
        T3["dsh / Cowork / Claude"]
    end

    subgraph Adapter["2. 统一接入层"]
        A1["SKILL.md + AGENTS.md（AI 行为协议与自动引导）"]
        A2["lbm CLI 核心命令（brief / pin / ingest / search / recall / ledger / sync）"]
        A3["lbm mcp（可选：面向无 Shell 权限客户端）"]
    end

    subgraph Engine["3. 轻量单文件内核（Go，零外部依赖）"]
        E1["Context Assembler（合并个人总脑 + 项目子脑铁律与记忆地图）"]
        E2["Ingest & Auto-Seal（写入 / 脱敏守卫 / 满阈值自动封块 Zstd）"]
        E3["Search & Recall（FTS5 + CJK 分词检索 / 偏移定位 / 邻域拼凑）"]
        E4["Storage Driver（默认本地 pread / 可选 HTTP Range 只读）"]
    end

    subgraph Vaults["4. 双层便携记忆体（纯文件夹，存储无关）"]
        subgraph Global["个人总脑 Global Brain（网盘 / NAS / 私有 Git）"]
            G1["pins/ 个人画像、习惯、长期偏好"]
            G2["packs/ 跨项目个人知识与历史冷存"]
            G3["assets/ 个人图片与文件原件 + 文本侧车"]
        end

        subgraph Project["项目子脑 Project Brain（工作目录 / 团队 Git 共享）"]
            P1["pins/ 项目铁律、规范、术语（纯 Markdown，进同步）"]
            P2["ledger/ 分片追加式 JSONL 账本（0 合并冲突，进同步）"]
            P3["packs/ 不可变 .zstpack + .blocks.bin（10x 无损冷存）"]
            P4["assets/ 原件（SHA-256 去重）+ 文本侧车"]
            P5[".cache/index.sqlite（FTS5 派生索引，忽略同步，1秒重建）"]
        end
    end

    Tools --> Adapter
    A1 --> A2
    A3 --> Engine
    A2 --> Engine
    Engine --> Global
    Engine --> Project
```

### 双层脑隔离与合并机制
* **个人总脑（Global Brain）**：默认位于 `~/.lbm/global/`（可通过环境变量 `LBM_GLOBAL_DIR` 指向网盘或 NAS 目录），存放个人长期偏好、跨项目知识、个人助理历史。
* **项目子脑（Project Brain）**：位于项目根目录 `.lbm/`，随项目 Git 或团队共享目录同步。
* **合并开关**：
  * 默认模式：`lbm brief` 自动合并「个人总脑精简偏好 + 当前项目全部活跃铁律 + 当前记忆地图」。
  * 隔离模式：`lbm brief --project-only`（或在项目配置中设 `inherit_global: false`），**严格屏蔽个人总脑**，适用于团队共享项目或纯净上下文场景。

---

## 三、目录结构与同步规范

一个标准的项目子脑（或个人总脑）文件夹结构如下：

```text
.lbm/
├── lbm.yaml                  # 仓库元配置（名称、inherit_global、封块阈值、远程只读地址等）
├── pins/                     # [进同步] Layer 0: 置顶铁律（纯 Markdown + YAML Frontmatter）
│   ├── 00-rules.md           # 核心约束、红线、工作流约定
│   ├── 10-glossary.md        # 术语表 / 口径定义（自由扩展，可按场景增删文件）
│   └── ...
├── ledger/                   # [进同步] Layer 1: 追加式事件与任务账本（按设备/日期分片，防冲突）
│   ├── 2026-11-winA.jsonl    # 追加记录：任务状态变更、新决策、里程碑摘要
│   └── 2026-11-macB.jsonl
├── hot/                      # [进同步] 热区未封块原文（JSONL，攒满阈值自动封入 packs/）
│   └── active-winA.jsonl
├── packs/                    # [进同步 / 可选放服务器] Layer 3: 不可变无损压缩冷存
│   ├── manifest.json         # 所有压缩包清单（pack_id、块数、记录数、起止时间、校验和）
│   ├── p-20261128-a1b2.zstpack      # 连续拼接的 Zstd 压缩块（封块后永不修改）
│   └── p-20261128-a1b2.blocks.bin   # uint64 LE 字节偏移数组（长度 = 块数 + 1）
├── assets/                   # [进同步 / 大文件可选外链] 二进制资产（图片/PDF/Excel 等）
│   ├── blobs/                # 按 SHA-256 命名去重原件（如 e3b0c4...png）
│   └── sidecars/             # 对应的轻量文本描述 JSON（OCR、描述、Prompt、页码、标签）
└── .cache/                   # [加入 .gitignore，不同步！] Layer 2: 本地派生索引
    └── index.sqlite          # SQLite + FTS5 全文倒排索引 + 元数据寻址表（可随时秒级重建）
```

---

## 四、四大通用原语与数据格式规范

### 1. Layer 0：`pins/*.md`（永不压缩的置顶铁律 + Token 预算保护）
使用标准 Markdown + 轻量 YAML Frontmatter，人类可直接编辑、Git 可直接做 Diff 评审：

```markdown
---
id: pin_style_01
priority: 10            # 数值越小越靠前注入
scope: project          # global | project
inject: always          # always（每次 brief 全量注入）| lookup（大词典/大人物表，防置顶层膨胀）
status: active          # active | superseded
supersedes: []          # 被替代的旧规则 ID（审计留痕，防止新旧设定打架）
updated_at: 2026-11-28T00:15:00+08:00
author: user/codex
---

## 核心口径约定
- 所有输出引用库内原文时顺手附带 `ref_id` 或原路径即可；推理与建议自由发挥。
- 遇到不确定的边界条件，先记录到 ledger 待确认。
```

* **防 Layer 0 膨胀机制（Token Budget Guard）**：
  * `inject: always` 仅放核心红线与全局设定，默认软上限 **2,000 Tokens**（超限时 `lbm brief` 给出精简告警）；
  * 像 1500 条古籍术语表、几百人的人物卡、大型实体映射表可标记 `inject: lookup`：`lbm brief` 只注入 1 行摘要提示，平时走统一检索，且在 `lbm recall` 召回原文时可自动扫描原文命中了哪些 `lookup` 词条并随文附带。

### 2. Layer 1：`ledger/*.jsonl`（追加式账本与进度流）
每行一条不可变事件，按 `设备ID` 分片写入，多人/多设备 Git 合并 **0 冲突**。既支持批量任务进度接力，也支持普通项目的决策日志：

```json
{"id":"ev_001","ts":1795800000,"kind":"task","task_id":"t_0640","status":"done","agent":"codex","ref_ids":["c_0640"],"payload":{"level":"L3","category":"个人敏感信息"},"note":"含手机号字段"}
{"id":"ev_002","ts":1795800120,"kind":"decision","agent":"opencode","summary":"确认日志表中的脱敏 user_id 归为 L2","supersedes":"ev_old_12"}
```

### 3. Layer 3：`packs/`（不可变 Zstd 分块冷存）
延续 `ziwei-doushu` 经验证的「分块压缩 + 偏移索引 + 局部定位」方案，升级为更适合增量写入的 **Zstd** 格式：
* **单条记录格式（Block 内为 JSONL）**：
  ```json
  {
    "ref_id": "c_20261128_000142",
    "ts": 1795800000,
    "source_type": "chat",
    "source_path": "2025/财务归档/工行8842_2023.xlsx",
    "locator": "Sheet:9月!R12",
    "extract_method": "native",
    "extract_conf": 1.0,
    "status": "ok",
    "session_id": "group_project_alpha",
    "seq": 142,
    "speakers": ["成员甲", "成员乙"],
    "tags": ["报销", "合同"],
    "summary": "成员甲说明5万以上报销需附合同编号",
    "content": "（100% 原始完整文本，0 失真）",
    "asset_refs": []
  }
  ```
* **不可解析文件显式留痕（严禁静默漏件）**：
  * 遇到加密 PDF/Excel、损坏压缩包或极模糊扫描件时，写入一条 `status: "unreadable"` 的占位记录（保留 `source_path`、文件大小、修改时间与失败原因），并在 `lbm brief` 的记忆地图中显眼提示未解析数量，确保财务、法务、审计等场景绝不静默遗漏。
* **分块封包规则**：
  * 热数据先追加写入 `hot/active-<device>.jsonl`（可读、零延迟）；
  * 当热文件达到阈值（默认每 **64 KB** 原始文本或每 **32 条**记录成 1 块，每 **8 MB** 原始数据封 1 个独立 `.zstpack`）或手动执行 `lbm seal` 时，使用 **Zstd (level 3–6)** 逐块压缩，写出不可变的 `.zstpack` 与 `.blocks.bin`（`uint64 LE` 偏移表，每块仅占 8 字节）；
  * 封块后直接通过 `pread(fd, startByte, endByte - startByte)` 毫秒级读取单块并解压，内存附带轻量 LRU 缓存。
* **存储抽象接口（`BlockStore`）**：
  * `LocalFileStore`（默认）：直接 `pread` 本地/网盘挂载/NAS 文件；
  * `HTTPRangeStore`（可选）：标准 `Range: bytes=start-end` 读取任意静态 HTTP 服务（Nginx / Caddy / WebDAV / OSS），无需下载全包。

### 4. `assets/`（图片与二进制文件的「原件 + 侧车」双模式）
**禁止将图片/PDF 直接 Base64 塞入文本块**，采用内容寻址与侧车双存，并支持两种原件管理模式：
* **模式 A：托管拷贝模式（默认，适合跨设备/Git 同步的小图片与参考素材）**：按 SHA-256 存入 `assets/blobs/<sha256>.<ext>`，自动去重。
* **模式 B：外链索引模式（`--link-only`，适合本机海量归档，如 15 GB / 8000 份财务文件）**：原文件留在原硬盘路径不动、零重复拷贝，仅记录 `source_path` + `sha256` + `mtime` 指纹。
* **侧车**：`assets/sidecars/<sha256>.json` 存放完整相对路径、文件名、媒体类型、OCR 文字（附置信度）、图片内容描述、画风/Prompt 参数、关联 `ref_id` 与标签，并同步建入 SQLite FTS5 索引。AI 检索时只消耗极少文本 Token，真正需要看图或人工核对原件时再直接打开原件路径。

---

## 五、核心痛点解法：AI 如何触发检索 & 跨时间拼凑组装？

### 1. 解决「AI 怎么知道去查记忆」与「写入摩擦力」
* **常驻记忆地图（Memory Map）**：`lbm brief` 输出的末尾附带约 200–400 字的**动态总览**（由本地 SQLite 自动聚合统计：库内有哪些数据源、高频人物/实体、书目/主题、时间跨度、待办任务数、以及 `unreadable` 待人工复核文件数）。AI 哪怕前面聊的是闲言碎语，只要用户提到库里有的线索，看一眼地图就能立刻意识到该查 `lbm`。
* **双通道低摩擦写入**：
  * 批量外部资料（文档目录、表格、聊天导出、财务归档）走 `lbm ingest` 一次导入；
  * 日常个人助理对话不存垃圾闲聊，仅在出现明确新设定、长期偏好或重要结论时，由 AI 在合适时机轻提示或调用 `lbm pin / ingest --note` 沉淀。

### 2. 解决「不遍历文件库 + 未知时间精确寻址 + 全库统一检索」
本地 `.cache/index.sqlite` 平铺了全库所有时间段、所有压缩包的元数据与倒排索引，并**统一收口四类数据**：`packs/` 原文、`ledger/` 决策与已完成结果、`assets/` 文本侧车、`pins/` 中的 `lookup` 大词典。

```sql
-- 元数据与物理寻址表
CREATE TABLE chunks (
    ref_id         TEXT PRIMARY KEY,
    kind           TEXT NOT NULL,      -- pack | hot | ledger | asset | pin_lookup
    pack_file      TEXT NOT NULL,      -- 指向具体 .zstpack / hot / ledger / sidecar 文件
    block_idx      INTEGER NOT NULL,   -- 压缩块编号（非压缩文件为 -1）
    item_idx       INTEGER NOT NULL,   -- 块内行号
    ts             INTEGER,            -- 时间戳（支持未知时间查询或模糊时间范围过滤）
    source_type    TEXT,               -- chat | doc | book | table | asset | note | decision
    source_path    TEXT,               -- 完整父目录 + 文件名（作为一等检索线索）
    locator        TEXT,               -- 精确位置（Sheet名 / PDF页码 / 行号）
    extract_method TEXT,               -- native | ocr | manual
    extract_conf   REAL,               -- 抽取/OCR 置信度（0.0~1.0）
    status         TEXT DEFAULT 'ok',  -- ok | unreadable
    session_id     TEXT,               -- 所属群聊 / 书名 / 文档路径
    seq            INTEGER,            -- 同一 session 内的连续序号（用于邻域扩展）
    speakers       TEXT,               -- 参与人/实体（逗号分隔）
    tags           TEXT,               -- 标签
    summary        TEXT                -- 一行摘要
);
CREATE INDEX idx_chunks_session_seq ON chunks(session_id, seq);
CREATE INDEX idx_chunks_ts ON chunks(ts);
CREATE INDEX idx_chunks_type ON chunks(source_type);
CREATE INDEX idx_chunks_status ON chunks(status);

-- FTS5 全文倒排索引（统一索引：完整路径与文件名 + 正文 + 摘要 + 人名 + 标签）
CREATE VIRTUAL TABLE chunks_fts USING fts5(
    ref_id UNINDEXED,
    tokens,       -- Go 预处理后的可检索词流（全半角/大小写规范化 + CJK 双字/分词）
    tokenize = 'unicode61'
);
```

* **路径与文件名一等权重**：哪怕扫描件文件名叫 `IMG_001.jpg` 且正文未出现城市名，只要其父目录含 `2023年B市`，`source_path` 编入 FTS5 后仍可 100% 命中。
* **应对口语/数字变体（如“5万” vs “五万”）**：Go 索引侧做轻量规范化；同时在 `SKILL.md` 引导 AI 在首次命中过少时自动放宽条件或换同义词二次检索（让 LLM 自己当查询改写器，零额外向量库开销）。

### 3. 解决「跨时间碎片拼凑组装」：两步渐进式回忆
1. **第一步：`lbm search` 返回时间线聚类线索（极省 Token）**
   * 不直接吐全文，而是将命中结果按 `session_id + 时间窗口` 聚成线索卡片，每组只给时间、参与人、1 行摘要与 `ref_id`（约 150 Token）。
2. **第二步：`lbm recall <ref_id...> --around N` 邻域无损拼凑**
   * 根据 `session_id` 和 `seq`，自动拉取命中条目**前 N 条与后 N 条**（跨压缩块边界自动无缝衔接）；
   * 自动合并重叠区间、去重、按时间戳正序输出干净的对话/原文汇编视图，只解压命中的极少数 Zstd 块。

---

## 六、真实性保障、反“偷懒”原则与安全守卫

### 1. 用「确定性溯源 + 代码校验」保障真实性，不靠说教式 Prompt 限制模型
过度在 Prompt 里堆砌“绝对禁止猜测、不确定的不许回答”会导致模型产生**防御性偷懒**（动辄拒答或把原始数据原样一吐了之、不愿思考关联线索）。本架构采用**“放开模型推理，收紧工具溯源”**的解法：
1. **工具层客观标注可信度**：每条召回内容自带不可篡改的出处印章（`ref_id`、`source_path`、`locator`、`extract_method: native|ocr`、`extract_conf`）。原生电子文件 100% 确定性保真；OCR 识别件标明置信度，关键金额/条款可直接点击原文件复核。
2. **极简低摩擦协议（不扼杀推理）**：在 `SKILL.md` 里只保留一条轻规则——*“凡引用库内查到的原文或事实，顺手标上 `ref_id` 或原路径；你自己的关联推理、补缺建议正常输出即可，不必畏手畏脚。”*
3. **纯代码级事后验真（`lbm verify`）**：针对高严谨交付物（税务清单、千表分类结果、法律审计报告），提供纯 Go 代码验真命令——**0 LLM 参与、毫秒级扫描交付文档中的所有 `ref_id` 与文件路径**，自动核对：① `ref_id` 是否真实存在（瞬间抓出编造引用）；② 原文件是否存在且哈希未变；③ 附带标注哪些引用来自 `ocr` 需人眼复核金额。

### 2. 安全守卫与隐私边界（面向 Git、团队共享与敏感财务资料）
* **写入前脱敏守卫（Secret Guard）**：在 `ingest`、`pin`、`ledger` 写入前，内置轻量正则扫描常见高危凭证（API Key、SSH Private Key、带密码数据库连接串），命中时默认拒绝写入（支持 `--redact` 自动打码或 `--allow-secret` 放行），防止把密钥误推 GitHub。
* **100% 本地离线优先**：压缩、建库、索引、检索、验真全部本地离线执行；面对企业财务/涉密资料时，可直接搭配本机开源模型全离线运行，或仅向云端 AI 暴露目录结构与脱敏摘要。

---

## 七、最小核心 CLI 命令集（11 个命令）

设计原则：**命令极少、参数直观、默认输出对 LLM 友好的紧凑文本（同时支持 `--json`）**，让任何 AI 看一眼 `SKILL.md` 就能零出错调用。

| 命令 | 核心作用 | 典型示例 |
|---|---|---|
| `lbm init` | 初始化项目子脑/个人总脑，并生成 `SKILL.md` 与 `AGENTS.md` | `lbm init --name "my-project"` |
| `lbm brief` | **会话开场必调**：输出置顶铁律 + 当前任务进度 + 记忆地图（含 `unreadable` 提醒） | `lbm brief` / `lbm brief --project-only` |
| `lbm pin` | 新增、更新或废止（supersede）置顶铁律，支持 `always \| lookup` | `lbm pin add --file 10-glossary.md --inject lookup "..."` |
| `lbm ingest` | 导入文本、聊天记录、文档或资产（支持 `--link-only` 外链与 `unreadable` 留痕） | `lbm ingest ./docs/ --link-only --type doc` |
| `lbm stash` | **管道卸载大输出**：从 stdin 读取长日志/命令输出直接冷存，仅回显头尾摘要 + `ref_id` | `cmd \| lbm stash --tag build-log` |
| `lbm tree` | **目录树鸟瞰**：按路径/书目/会话层级展示库内结构与条目统计 | `lbm tree` / `lbm tree 2023/` |
| `lbm search` | 毫秒级统一检索（原文/账本/侧车/路径/大词典），返回时间线聚类线索 | `lbm search "报销" --speaker 成员甲 --type chat` |
| `lbm recall` | 按 `ref_id` 毫秒解压精确原文，支持邻域扩展、跨时间拼凑与自动附带命中词条 | `lbm recall c_0142 c_0891 --around 3` |
| `lbm ledger` | 通用任务账本与决策流（支持可选 `depends_on` 依赖调度、拉取下一批、提交结果） | `lbm ledger next --limit 15` / `lbm ledger done ...` |
| `lbm sync` | 重建/增量更新本地 SQLite FTS5 索引 + 热区自动封块（`seal`） | `lbm sync`（换设备拉完 Git 后跑一次） |
| `lbm verify` | **纯代码级验真**：秒级核验输出报告中所有 `ref_id` 与文件路径的真实性 | `lbm verify ./tax-checklist.md` |

> 扩展子命令（Phase 3）：`lbm mcp` —— 直接复用了上述同一套内核逻辑，通过 stdio 暴露为标准 MCP Server。

---

## 八、分阶段 MVP 实施路线

### Phase 1：最小可用内核（优先跑通真实场景）
* 搭建 Go 项目骨架（纯 Go `klauspost/compress/zstd` + `modernc.org/sqlite`）。
* 实现双层脑定位（Global + Project + `--project-only`）与 `pins/` 加载合并。
* 实现 `hot/*.jsonl` 写入 + `seal` 封块为不可变 `.zstpack` + `.blocks.bin` + `pread` 毫秒解压。
* 实现本地 `.cache/index.sqlite`（含中文 CJK 分词预处理）与 `lbm sync` 秒级重建。
* 实现 `lbm brief`、`lbm search`（时间线聚类）、`lbm recall --around N`（邻域去重拼凑）、`lbm ledger`（批量接力）。
* **验收标准**：直接拿手头真实任务（如批量表分级分类 / 书籍与聊天归档）在 Codex + OpenCode 之间实测接力与回忆准确率。

### Phase 2：完整工作台、多模态侧车与代码级验真
* 实现 `assets/` 双模式（托管拷贝 + `--link-only` 外链索引）与文本侧车、`unreadable` 留痕。
* 实现 `lbm verify` 纯代码级事后验真（核验输出文档中的所有 `ref_id`、原文件路径与 OCR 复核标记）。
* 实现写入前 Secret Guard 脱敏守卫。
* 内置 `lbm init` 自动生成适配 Codex / OpenCode / Antigravity / WorkBuddy / dsh / Cowork 的标准 `SKILL.md` 与 `AGENTS.md`（采用轻约定原则，不堆砌禁令防模型偷懒）。
* 完善跨平台编译脚本（Windows `.exe` / macOS arm64+amd64 / Linux amd64）。

### Phase 3：按需演进（试用反馈后决定）
* 增加 `lbm mcp` 标准 MCP Server 模式。
* 增加 `HTTPRangeStore`（支持直接挂载自有服务器 Nginx / WebDAV 上的远端 `.zstpack`）。
* 视 FTS5 真实试用效果，决定是否引入可选的轻量本地语义向量补位检索。
