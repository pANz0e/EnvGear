你的上一次输出不是合法的计划 JSON。请修正。

# 任务

- 任务标识：`{{.TaskID}}`
- 用户原话：{{.Task}}
- 工作目录：`{{.WorkspaceDir}}`

# 解析器报告的错误

```
{{.Errors}}
```

# 上一次的输出（可能已被截断）

```
{{.Previous}}
```

# 要求

- **只输出一个 JSON 对象**，不要任何解释文字，不要代码块围栏，不要调用工具。
- 修掉上面列出的每一个问题，其余内容尽量保持原样。
- 如果某处确实无法满足（例如缺少关键信息而 `allow_autofill` 为 false），
  把 `decision` 改为 `need_info` 并在 `open_questions` 里说明缺什么。
- 若输出过长，请优先保证 `guide.containers`、`guide.stages`、`guide.acceptance` 完整，
  并压缩 `assumptions`、`design_notes` 的文字。
- 如果错误涉及 `usage.poc.negative`：没有 `task.cve.patch_version` 就**删掉整个 negative 块**，
  不要为了保留对照而编一个修复版本。
- 不要因为「还想再验证一下」而重新开始探索；现在只做格式修复与缺失字段补齐。
