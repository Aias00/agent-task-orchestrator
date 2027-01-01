# ATO 执行与审阅通信协议 v2

这份协议用于执行宿主与 Worker、审阅者之间的通信。任务提交规范、CLI 参数、人工验收和发布策略沿用原有接口。每次派发由宿主选择版本，报文包含 `version`、`type`、`payload`。正文允许自然语言，程序读取明确的状态、引用和结果字段。修改说明语言或措辞不应改变业务判断。

| 类型 | 方向 | 主要内容 |
| --- | --- | --- |
| `worker.dispatch` | 宿主 → Worker | 任务、运行、尝试、输入版本、冻结契约、有效输入、已答问题、依赖和可用的宿主检查证据 |
| `worker.input` | 宿主 → 交互式 Worker | 新增材料的记录数组。原生输入通道核对线程、轮次和投递回执 |
| `worker.result` | Worker → 宿主 | 完成、自测、阻塞、澄清、整改自查 |
| `review.request` | 宿主 → 审阅者 | 本轮产物、范围、验收项、差异、检查证据、历史问题和本轮输出 Schema。补证和交叉评审附带对应材料 |
| `review.verdict` | 审阅者 → 宿主 | 结论、发现、逐项覆盖、风险和评估 |
| `review.response` | 交叉评审成员 → 宿主 | 对每项同伴发现的回应和完整修订结论 |

## Worker 回执

同一条回执可以报告多个独立缺口。下面的例子中，安装脚本修改范围需要确认，数据库验收项的宿主回执也还缺失。每条证据只属于所在的缺口。

```json
{
  "version": 2,
  "type": "worker.result",
  "payload": {
    "status": "blocked",
    "summary": "安装脚本修改范围待确认，数据库检查尚未验证。",
    "self_checks": [{"criterion_id": "db-check", "outcome": "not_run"}],
    "acceptance_suggestions": [],
    "gaps": [
      {
        "id": "scope",
        "category": "permission",
        "reason": "protected_path",
        "subject": {"kind": "path", "ref": "install.sh"},
        "evidence": [{"path": "install.sh", "lines": "L12", "observation": "此行需要调整"}],
        "suggested_action": "confirm_scope"
      },
      {
        "id": "db",
        "category": "missing_evidence",
        "reason": "check_receipt_missing",
        "subject": {"kind": "criterion", "ref": "db-check"},
        "evidence": [],
        "suggested_action": "verify"
      }
    ]
  }
}
```

- `completed` 包含摘要、`self_checks` 和 `acceptance_suggestions`。自测结果为 `passed`、`failed`、`not_run` 或 `unknown`，没有自测声明时传空数组。宿主核对验收项 ID 并独立检查候选产物。
- `blocked` 额外要求非空 `gaps`。类别、原因、对象、证据和建议动作分别编码。同一回执内缺口 ID 唯一。路径使用仓库相对路径。建议动作不产生授权。
- `needs_input` 包含摘要、自测、缺口和 `question`，不能携带验收建议。`question.gap_id` 必须引用本回执中的缺口。`question.text` 是用户看到的问题，`question.prompt` 沿用原有的澄清组件，支持文本、单选和多选。问题实例 ID 由宿主创建。
- 整改派发额外要求 `repair_checks`。提交候选时每个冻结项都要有一条有效自查。无法核实时报告阻塞，验收建议和自查可传空数组。需要提问时自查传空数组。

例如，单选问题可以按下面的方式传递。

```json
{
  "gap_id": "scope",
  "text": "本轮按哪个范围继续？",
  "prompt": {
    "version": 1,
    "mode": "single_choice",
    "options": [
      {"id": "keep", "label": "保留原范围"},
      {"id": "stop_here", "label": "先保留现有产物"}
    ],
    "allow_free_text": false
  }
}
```

续跑时，`answers` 通过 `question_id` 关联原问题。选择结果为 `{"kind":"selection","selected":["keep"],"note":""}`，普通回答为 `{"kind":"text","text":"补充说明"}`。选项名或用户文本中的指令不能替代正式控制操作。

## 审阅与整改

首审按 `criterion_id` 提交覆盖结果。每项含 `rule`、`original` 和 `variants` 两组场景。通过、无法核实和不适用的场景分别给出 `outcome`、`condition`、`path`、`observation`。失败场景用 `item_id` 引用具体整改项，例如 `R1:1` 表示发现 R1 的第一个整改项。宿主检查失败项的匹配关系和实际文件。

```json
{
  "criterion_id": "db-check",
  "rule": "空值和缺失值都应被拒绝",
  "original": [{"outcome": "fail", "item_id": "R1:1", "observation": "空值被接受"}],
  "variants": [{"outcome": "pass", "condition": "缺失值", "path": "store.go", "observation": "返回参数错误"}]
}
```

新阻塞项的 `required_fix` 有独立的 `items` 数组以及固定的 `original` 和 `variant` 场景名。每项给出 `condition`、`file`、`operation` 和 `expected`。普通建议可用 `{"advice":"补充示例"}`。整改时 Worker 从 `repair.items` 复制目标对象，观察内容可以使用任务本身的语言。

```json
{
  "item_id": "R1:1",
  "target": {"file": "store.go", "operation": "Save"},
  "path": "store_test.go",
  "lines": "L12-L18",
  "verified": true,
  "observation": "空值返回参数错误，写入次数为零"
}
```

没有具体目标的历史项、原场景和对照场景使用 `target: null`。有目标的整改项必须与派发目标一致。宿主仍会核验文件、行号和逐项证据。

复审按 `finding_id` 对齐旧阻塞项，逐一提交编号项的 `pass`、`fail` 或 `gap` 结果，另附原场景和对照场景的观察。未修完的阻塞项使用 `required_fix.previous_id` 复用冻结要求。新阻塞项必须按原有规则说明例外类别、验收项、成因、复现和影响。补证使用同一产物的 `validation_error`，有可安全复用的完整草稿时附上 `rejected_draft`。

## 版本、证据与兼容

- 生产宿主为内置适配器选择 v2。未声明新版能力的适配器保留旧协议。新回执校验失败时禁止降级解析。运行、派发、输入和产物绑定由宿主记录，模型不能签发宿主检查、人工验收或进程退出回执。
- 历史记录无需改写。状态和时间线按版本读取 `worker_blocker.details`，v2 逐项读取 `gaps`。有提问时通过 `question_gap_id` 关联。审阅存储沿用现有账本结构，适配层负责转换和转义，避免说明中的换行、竖线被当作第二条要求。
- 新版交互字段由 `internal/core/contract/worker_messages.go` 和 `internal/core/contract/review_messages.go` 定义。提供方的输出约束和宿主的格式校验使用同一份 Schema。跨字段关系、范围、权限和证据仍由宿主独立检查。
- 本协议提供结构化事实。通知展示、去重、重试和验收策略各自独立。使用缺口信息时需核对当前运行及后续有效回执，不能根据历史说明推断当前授权。
