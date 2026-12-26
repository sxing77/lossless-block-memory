# 小葫芦接入 LBM 0.6.0-rc.2

## 新旧客户端共用一个库

从 rc.2 开始，所有新写入的决策（含批量导入）保存在 `ledger/*.decisions`，内部仍是逐行 JSON。任务继续使用 `ledger/*.jsonl`。备份或同步时应包含整个 ledger 目录。新版使用独立的 `.cache/index-v2.sqlite`，首次重建会读取旧索引中的召回计数。旧版读不到新决策，也无法判断历史决策是否已被新版撤销。请在新版查看当前有效决定。混用期间不要在旧版执行依赖召回次数的清理。

原有 JSONL 不会被改写。曾用 rc.1 写入同一库的用户应注意，旧版仍能看见当时写入 JSONL 的事件。rc.2 的隔离只覆盖新写入。旧版查询失败或无命中时，不得推断没有相关决定。首次切换版本或外部复制数据库后，可以用该版本执行 `sync` 重建自己的索引。

小葫芦客户端将“小葫芦”和“xiaohulu”映射到稳定 ID `xiaohulu`，查询时兼容两个标签。新记录统一写英文 ID。LBM 的 `--project` 仍按标签精确匹配，未在通用引擎中硬编码产品名称。两个名称下已有的决策不会自动合并或跨标签替代。

JSONL 推荐传 `source_type`、`session_id` 和字符串数组 `tags`。rc.2 也能识别旧适配器的 `type`、`session`，标准字段优先，命令行 `--tag` 会补入记录并去重。非法 UTF-8 文本会在写入前报错，调用方应按实际来源编码转换后重试。`wrap` 遇到非 UTF-8 输出直接透传两个流并保留退出码，不生成虚假引用。历史校验异常不会自动重算哈希。

以下 PowerShell 示例从仓库根目录运行，创建独立的示例库。把示例中的确认操作用于真实项目之前，先取得用户对具体内容的明确确认。

```powershell
$lbm = (Resolve-Path .\dist\lbm-0.6.0-rc.2-windows-amd64.exe).Path
$dir = Join-Path $env:TEMP ("lbm-demo-" + [guid]::NewGuid())
& $lbm init --dir $dir --no-inherit
$p = @('--vault', $dir, '--project', 'xiaohulu')
& $lbm ingest @p --note '示例会议记录，日报保留七天' --ref-id meeting1
& $lbm ledger decision @p --source ai '建议将日报保留三十天'
$a = & $lbm ledger decision @p --topic retention --source user --confirmed --refs meeting1 '日报保留七天' --json | ConvertFrom-Json
$b = & $lbm ledger decision @p --source user --confirmed --supersedes $a.id '日报保留十四天' --json | ConvertFrom-Json
& $lbm ledger decision @p --category preference --source user --confirmed '偏好中文摘要'
& $lbm ledger decision @p --category status --source user --confirmed '已完成导入验证'
& $lbm brief @p --json
& $lbm search @p -json '日报'
& $lbm search @p -json --history '日报'
& $lbm recall --vault $dir $a.id --json
& $lbm ledger decision @p --source user --confirmed --conflicts $b.id '日报永久保留'
& $lbm brief @p
& $lbm ledger decision @p --source user --confirmed --revoke $b.id '撤销十四天的规定'
& $lbm ledger decision @p --source user --confirmed --expires '2030-01-01T00:00:00+08:00' '临时启用预览'
```

## 读取规则

- 先执行 `lbm version`。0.5.1 只调用原有 `search -json`、`recall`。字段缺失时按未知处理，不能把未过滤结果作为项目决策。候选版使用 `brief --project xiaohulu --json` 和 `search --project xiaohulu -json 关键词`。跨库时建议指定同一个 `--vault`，按库和 ref 联合定位。
- `--scope` 选择物理库范围，`--project` 精确匹配项目标签，区分大小写。项目简报读取所选单库，搜索沿用原有联邦范围。普通记录用 `ingest --project xiaohulu` 或旧标签 `--tag project:xiaohulu` 标记。未标项目的旧决策不会按内容推断归属。旧事件可用新项目事件的 `--refs` 引用。
- 项目简报固定返回 `project` 和五个数组 `decisions`、`preferences`、`recent_status`、`pending`、`conflicts`。只取账本显式事件，状态最多五条，空数组表示没有对应证据。普通笔记通过搜索获取。事件 `id` 可回查，`ref_ids` 为可选证据链接，调用方负责确保引用存在。
- 按 `hits` 原顺序消费，沿用 `ref_id`、`ts`（Unix 秒）、`kind`、`source_type`、`source_path`、`score` 等。新增可选字段 `project`、`source`、`category`、`topic`、`decision_state`、`ref_ids`、`supersedes`、`conflicts`、`revoke` 和 `expires_at`（Unix 秒）。普通条目 source 沿用 source_type。保留原 status 的读取状态含义。仅当 category 为 decision、decision_state 为 active、source 为 user 且项目匹配时，作为已确认项目决定。
- 默认搜索包含普通记录、生效事件和未标项目的旧版 legacy 事件（仅无项目过滤时）。`--history` 同时返回 pending、conflict、expired、superseded、revoked 和撤销操作 revocation，仍受查询条件及 limit 限制。直接 `recall <id>` 读取历史原文，不代表当前有效性。

## 写入与冲突

只有 `--source user --confirmed` 声明为用户确认。该声明由调用方负责，CLI 不验证操作者身份。AI 建议用 `--source ai`，自动摘要用 `--source summary`，未注明来源默认为 unknown。这些新增事件进入待确认区。确认待定内容时追加一条用户确认事件并用 `--supersedes` 指向待定事件。撤销和替代必须同项目、同类别。撤销操作需写明原因。已到期或已撤销的替代项不会自动恢复其前任。

同一个项目和类别中的 `--topic` 表示互斥选择。并行替代同一前任、明确的 `--conflicts` 关系或同一互斥主题的多条生效选择会进入冲突区。冲突由用户明确撤销不采纳的选项解决。系统不会从自然语言自动推断矛盾，也不会按写入时间选胜者。到期在读取时判断。旧版程序不理解新事件的状态，使用新写入功能后避免用旧版简报做决策。
