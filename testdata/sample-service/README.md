# sample-service

一个最小的 Go HTTP 服务，用于调试 EnvGear 规划器。

## 运行

```bash
go run . --addr :8080
```

## 接口

| 路径 | 说明 |
|---|---|
| `/healthz` | 健康检查，返回 `{"status":"ok"}` |
| `/version` | 返回服务版本 |

## 环境变量

| 变量 | 默认值 | 说明 |
|---|---|---|
| `SAMPLE_ADDR` | `:8080` | 监听地址 |

## 构建

```bash
go build -o bin/sample-service .
```

无外部依赖，只需要 Go 1.21+。
