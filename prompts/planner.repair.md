你的上一次输出不是合法的计划 JSON。请修正。

# 解析器报告的错误

```
{{.Errors}}
```

# 上一次的输出（可能已被截断）

```
{{.Previous}}
```

# 要求

- 只输出一个 JSON 对象，不要任何解释文字，不要代码块围栏。
- 修掉上面列出的每一个问题，其余内容尽量保持原样。
- 如果某处确实无法满足（例如缺少关键信息而 `allow_autofill` 为 false），
  把 `decision` 改为 `need_info` 并在 `open_questions` 里说明缺什么。
- 若输出过长，请优先保证 `guide.stages`、`guide.targets`、`guide.oracle` 完整，
  并压缩 `traceability`、`assumptions` 的文字。
