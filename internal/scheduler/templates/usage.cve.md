# 怎么用这个环境（CVE 复现）

- 任务：`{{.TaskID}}`
- 目标：{{.Summary}}
- 漏洞编号：`{{.CVEID}}`
- 被测组件：{{.Component}}
- 脆弱版本：`{{.VulnerableVersion}}`{{if .PatchVersion}} ／ 修复版本：`{{.PatchVersion}}`{{end}}

## 环境在哪

| 逻辑名 | 容器 | 镜像 | 端口 |
|---|---|---|---|
{{- range .Containers}}
| `{{.Name}}` | `{{.DockerName}}` | `{{.Image}}` | {{if .Ports}}{{.Ports}}{{else}}—{{end}} |
{{- end}}

进容器：

```bash
docker exec -it {{.Entry.DockerName}} bash
```

{{if .Entry.Desc}}入口说明：{{.Entry.Desc}}{{end}}
{{- if .Entry.HostURL}}

宿主访问：{{.Entry.HostURL}}
{{- end}}
{{- if .TriggerCondition}}

触发前提：{{.TriggerCondition}}
{{- end}}

## 怎么触发（PoC）

{{- with .POC}}
{{- if .HarnessPath}}
靶场来自物料（容器内 `{{.HarnessPath}}`）。
{{- else if .Harness}}
靶场来源：{{.Harness}}。
{{- end}}
{{- if .HTTPURL}}

1. 浏览器 / curl（在**宿主机**上执行）：

```bash
curl '{{.HTTPURL}}'
```
{{- else if .TriggerHTTP}}

1. HTTP 触发（原始形式，容器内视角）：`{{.TriggerHTTP}}`
{{- end}}
{{- if .TriggerCLI}}

2. 命令行触发（在容器内执行）：

```bash
docker exec -it {{$.Entry.DockerName}} {{.TriggerCLI}}
```
{{- end}}
{{- if .Expect}}

期望证据：`{{.Expect}}`
{{- end}}
{{- if .NegativeCmd}}

## 修复版对照（必须**不**触发）

```bash
docker exec -it {{$.Entry.DockerName}} {{.NegativeCmd}}
```

{{- if .NegativeExp}}
期望：`{{.NegativeExp}}`
{{- end}}
{{- end}}
{{- end}}

## 已验证的事实

- 验收结论：**{{.AcceptanceState}}**{{if .AcceptanceReason}}（{{.AcceptanceReason}}）{{end}}
- 验收命令：`{{.AcceptanceCmd}}`
{{- if .AcceptanceExpect}}
- 验收期望：{{.AcceptanceExpect}}
{{- end}}
- 证据目录：`{{.EvidenceDir}}`

{{- if .ExportDir}}

## 可复现产物

- 目录：`{{.ExportDir}}`
- {{if .ExportOfficial}}交付的是**项目自带的官方 docker 资产**（未做翻译）{{else}}是从构建配方翻译出来的自包含 Dockerfile{{end}}，验证：{{if .ExportVerified}}通过{{else}}未通过{{end}}
{{- end}}

{{- if .Notes}}

## 注意

{{- range .Notes}}
- {{.}}
{{- end}}
{{- end}}

## 停止与清理

{{- if .StopCommands}}
```bash
{{- range .StopCommands}}
{{.}}
{{- end}}
```
{{- end}}
{{- if .CleanupNote}}
{{.CleanupNote}}
{{- end}}
