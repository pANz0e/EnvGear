# 怎么用这个环境（项目部署）

- 任务：`{{.TaskID}}`
- 目标：{{.Summary}}
{{- if .ProjectName}}
- 项目：{{.ProjectName}}
{{- end}}
{{- if .ProjectRunHint}}
- 启动方式：{{.ProjectRunHint}}
{{- end}}

## 入口

{{- if .Access}}
| 入口 | 宿主地址 | 说明 |
|---|---|---|
{{- range .Access}}
| `{{.Container}}:{{.Port}}{{.Path}}` | {{if .URL}}{{.URL}}{{else}}（未发布到宿主，见下方"在容器内访问"）{{end}} | {{if .Desc}}{{.Desc}}{{else}}—{{end}} |
{{- end}}
{{- else}}
（计划里没有声明可访问入口）
{{- end}}

{{- if .Entry.HostURL}}

主入口：{{.Entry.HostURL}}
{{- end}}

## 环境在哪

| 逻辑名 | 容器 | 镜像 | 端口 |
|---|---|---|---|
{{- range .Containers}}
| `{{.Name}}` | `{{.DockerName}}` | `{{.Image}}` | {{if .Ports}}{{.Ports}}{{else}}—{{end}} |
{{- end}}

进容器（看日志、查文件）：

```bash
docker exec -it {{.Entry.DockerName}} bash
```

{{- if not .Entry.HostURL}}

> 端口没有发布到宿主机（或计划里没声明 publish），所以上面的地址是空的。
> 需要在容器内访问，例如 `docker exec -it {{.Entry.DockerName}} curl http://127.0.0.1:{{.Entry.Path}}`。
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
