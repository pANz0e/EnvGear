// Package container 是「控制面」与 docker 打交道的那一层：起容器、建网络、拍快照、回滚、清理。
//
// 设计取舍：
//   - 网络与容器一次性交给 docker compose 编排（网络创建、容器名解析、启动顺序都由它保证），
//     我们不自己拼 docker run 参数；
//   - 回滚用「改 compose 里的 image 后 force-recreate 单个 service」的方式，
//     这样 compose 的元数据（labels）不会丢，也不会变成孤儿容器；
//   - 快照用 docker commit，标签格式 envgear-<project>-<stage>，任务结束统一清理。
package container

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// PublishedPort 是端口映射；HostPort 为 0 表示由 docker 随机分配。
type PublishedPort struct {
	HostPort      int
	ContainerPort int
}

// Service 是一个要运行的容器。
type Service struct {
	Name    string
	Image   string
	Command []string
	// Entrypoint 可选：覆盖镜像自带的 ENTRYPOINT。空壳容器显式使用
	// ["/bin/sh","-c"] + ["sleep infinity"]，避免镜像的 ENTRYPOINT 把
	// sleep 当成脚本文件名（实测 `ENTRYPOINT ["sh"]` + `command: sleep infinity`
	// 会执行 `sh sleep infinity` 并立即退出）。
	Entrypoint []string
	WorkDir    string
	Env        map[string]string
	CPUs       float64
	Memory     string // 形如 "2Gi" / "512Mi" / "1g"
	Ports      []PublishedPort
	// DependsOn 是启动顺序依赖（compose 的 depends_on），只保证「先启动」，
	// 不保证「已就绪」——就绪仍由 ready_probe 判定。
	DependsOn []string
}

// Topology 是一次任务的多容器拓扑。
type Topology struct {
	Project string
	// Network 是任务私有网络的逻辑名；实际名会是 <Project>_<Network>。
	Network  string
	Services []Service
}

// ControlPlane 负责容器生命周期。
type ControlPlane struct {
	DockerBin string
	// WorkDir 是写 compose 文件的位置（通常是任务产出目录）。
	WorkDir string
}

// NewControlPlane 创建控制面。
func NewControlPlane(workDir string) *ControlPlane {
	return &ControlPlane{DockerBin: "docker", WorkDir: workDir}
}

func (c *ControlPlane) bin() string {
	if c.DockerBin == "" {
		return "docker"
	}
	return c.DockerBin
}

// composePath 返回该拓扑的 compose 文件路径。
func (c *ControlPlane) composePath(topo Topology) string {
	return filepath.Join(c.WorkDir, "docker-compose.yaml")
}

// NetworkName 返回实际网络名。
func NetworkName(topo Topology) string {
	net := topo.Network
	if net == "" {
		net = "tasknet"
	}
	return topo.Project + "_" + net
}

// ContainerName 返回某个服务的实际容器名。
//
// 计划里用的是逻辑名（web / victim），实际容器名带任务前缀，
// 避免两个任务同时跑时容器名撞车（container_name 是全局唯一的）。
func ContainerName(project, service string) string {
	return project + "-" + service
}

// PortSpec 把发布端口渲染成 compose 的 ports 条目。
// HostPort 为 0 时只写容器端口，让 docker 自动分配宿主端口。
func PortSpec(host, containerPort int) string {
	if host > 0 {
		return fmt.Sprintf("%d:%d", host, containerPort)
	}
	return fmt.Sprintf("%d", containerPort)
}

// SnapshotTag 返回某个 stage 的快照镜像标签。
func SnapshotTag(project, containerName, stageID string) string {
	return fmt.Sprintf("envgear-%s-%s-%s", project, containerName, stageID)
}

// -----------------------------------------------------------------------------
// compose 生成
// -----------------------------------------------------------------------------

type composeFile struct {
	Services map[string]composeService `yaml:"services"`
	Networks map[string]composeNetwork `yaml:"networks"`
}

type composeService struct {
	Image         string            `yaml:"image"`
	ContainerName string            `yaml:"container_name"`
	Entrypoint    []string          `yaml:"entrypoint,omitempty"`
	Command       []string          `yaml:"command,omitempty"`
	WorkingDir    string            `yaml:"working_dir,omitempty"`
	Environment   map[string]string `yaml:"environment,omitempty"`
	Volumes       []string          `yaml:"volumes,omitempty"`
	Ports         []string          `yaml:"ports,omitempty"`
	Networks      []string          `yaml:"networks,omitempty"`
	CPUs          float64           `yaml:"cpus,omitempty"`
	MemLimit      string            `yaml:"mem_limit,omitempty"`
	DependsOn     []string          `yaml:"depends_on,omitempty"`
}

type composeNetwork struct {
	Name string `yaml:"name"`
}

func buildCompose(topo Topology) *composeFile {
	netKey := topo.Network
	if netKey == "" {
		netKey = "tasknet"
	}
	f := &composeFile{
		Services: map[string]composeService{},
		Networks: map[string]composeNetwork{
			netKey: {Name: NetworkName(topo)},
		},
	}

	for _, s := range topo.Services {
		svc := composeService{
			Image:         s.Image,
			ContainerName: ContainerName(topo.Project, s.Name),
			Entrypoint:    s.Entrypoint,
			Command:       s.Command,
			WorkingDir:    s.WorkDir,
			Environment:   s.Env,
			CPUs:          s.CPUs,
			MemLimit:      memLimit(s.Memory),
			Networks:      []string{netKey},
			DependsOn:     s.DependsOn,
		}
		if len(svc.Command) == 0 {
			// 空壳常驻：容器生命周期与命令生命周期解耦，worker 后续用 exec 在里面干活。
			//
			// 必须显式给出 ENTRYPOINT。只写 command 会保留镜像自带的 ENTRYPOINT，
			// 例如基础镜像 `ENTRYPOINT ["sh"]` + `CMD ["-c","sleep 600"]` 时，
			// compose 的 `command: ["sleep","infinity"]` 会变成 `sh sleep infinity`
			// ——sh 把 sleep 当成脚本文件名，容器立刻退出，prepare 的物料复制
			// 就会报「container is not running」。
			svc.Entrypoint = []string{"/bin/sh", "-c"}
			svc.Command = []string{"sleep infinity"}
		}

		for _, p := range s.Ports {
			if p.ContainerPort <= 0 {
				continue
			}
			if p.HostPort > 0 {
				svc.Ports = append(svc.Ports, fmt.Sprintf("%d:%d", p.HostPort, p.ContainerPort))
			} else {
				// 只写容器端口 = 由 docker 随机分配宿主端口。
				svc.Ports = append(svc.Ports, fmt.Sprintf("%d", p.ContainerPort))
			}
		}
		f.Services[s.Name] = svc
	}
	return f
}

var memRe = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(gi|mi|ki|g|m|k|gb|mb|kb)?$`)

// memLimit 把计划里的 "2Gi" 之类的写法转成 compose 认的 "2g"。
func memLimit(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	m := memRe.FindStringSubmatch(v)
	if m == nil {
		return v
	}
	num := m[1]
	switch strings.ToLower(m[2]) {
	case "gi", "g", "gb":
		return num + "g"
	case "mi", "m", "mb":
		return num + "m"
	case "ki", "k", "kb":
		return num + "k"
	default:
		return num
	}
}

// writeCompose 写出 compose 文件。
func (c *ControlPlane) writeCompose(topo Topology) (string, error) {
	if err := os.MkdirAll(c.WorkDir, 0o755); err != nil {
		return "", fmt.Errorf("创建 compose 目录失败: %w", err)
	}
	f := buildCompose(topo)
	raw, err := yaml.Marshal(f)
	if err != nil {
		return "", fmt.Errorf("生成 compose 失败: %w", err)
	}
	path := c.composePath(topo)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		return "", fmt.Errorf("写 compose 文件失败: %w", err)
	}
	return path, nil
}

// -----------------------------------------------------------------------------
// 生命周期
// -----------------------------------------------------------------------------

// Prepare 生成 compose 文件并启动全部容器。
//
// 启动完成后容器以 sleep infinity 常驻：worker 后续都用 docker exec 在里面执行，
// 容器不会因为某条命令结束而退出，重试也不必重建容器。
func (c *ControlPlane) Prepare(ctx context.Context, topo Topology) error {
	path, err := c.writeCompose(topo)
	if err != nil {
		return err
	}
	if _, err := run(ctx, c.bin(), "compose", "-p", topo.Project, "-f", path, "up", "-d", "--remove-orphans"); err != nil {
		return fmt.Errorf("docker compose up 失败: %w", err)
	}
	// 启动后立刻确认容器真的在跑。镜像自带 ENTRYPOINT 时，只覆盖 CMD 很容易
	// 得到一个「创建成功但立即退出」的容器；等到复制物料时才报错会把原因藏起来。
	for _, s := range topo.Services {
		name := ContainerName(topo.Project, s.Name)
		if !c.WaitRunning(ctx, name, 15*time.Second) {
			logs := c.Logs(ctx, name, 30)
			return fmt.Errorf("容器 %s 启动后没有保持运行（镜像 %s）。docker logs 末尾:\n%s\n"+
				"提示：如果镜像自带 ENTRYPOINT，空壳容器需要显式覆盖 entrypoint。",
				name, s.Image, logs)
		}
	}
	return nil
}

// WaitRunning 等待容器进入运行状态。
func (c *ControlPlane) WaitRunning(ctx context.Context, name string, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		if running, err := c.Running(ctx, name); err == nil && running {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return false
		}
	}
}

// Logs 返回容器日志末尾若干行，用于解释启动失败。
func (c *ControlPlane) Logs(ctx context.Context, name string, tail int) string {
	if tail <= 0 {
		tail = 30
	}
	out, err := run(ctx, c.bin(), "logs", "--tail", strconv.Itoa(tail), name)
	if err != nil && strings.TrimSpace(out) == "" {
		return err.Error()
	}
	return strings.TrimSpace(out)
}

// Up 在已存在 compose 文件的情况下重新拉起（回滚后使用）。
func (c *ControlPlane) Up(ctx context.Context, topo Topology, services ...string) error {
	path := c.composePath(topo)
	args := []string{"compose", "-p", topo.Project, "-f", path, "up", "-d", "--remove-orphans"}
	args = append(args, services...)
	if _, err := run(ctx, c.bin(), args...); err != nil {
		return fmt.Errorf("docker compose up 失败: %w", err)
	}
	return nil
}

// Capacity 是宿主（Docker VM）给容器用的资源总量。
type Capacity struct {
	CPUs     float64
	MemBytes int64
}

// String 便于日志。
func (c Capacity) String() string {
	return fmt.Sprintf("%.1f CPU / %s", c.CPUs, HumanBytes(c.MemBytes))
}

// Budget 返回按比例折算后的预算。
func (c Capacity) Budget(ratio float64) Capacity {
	if ratio <= 0 || ratio > 1 {
		ratio = 0.4
	}
	return Capacity{CPUs: c.CPUs * ratio, MemBytes: int64(float64(c.MemBytes) * ratio)}
}

// HumanBytes 把字节数写成易读形式。
func HumanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2fGiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0fMiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0fKiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

// Capacity 读取宿主可用资源（docker info 反映的正是容器能用的量）。
func (c *ControlPlane) Capacity(ctx context.Context) (Capacity, error) {
	out, err := run(ctx, c.bin(), "info", "--format", "{{.NCPU}}|{{.MemTotal}}")
	if err != nil {
		return Capacity{}, fmt.Errorf("读取 docker 资源信息失败: %w", err)
	}
	parts := strings.Split(strings.TrimSpace(out), "|")
	if len(parts) != 2 {
		return Capacity{}, fmt.Errorf("docker info 输出不符合预期: %q", out)
	}
	cpus, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil {
		return Capacity{}, fmt.Errorf("解析 CPU 数失败: %w", err)
	}
	mem, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil {
		return Capacity{}, fmt.Errorf("解析内存失败: %w", err)
	}
	return Capacity{CPUs: cpus, MemBytes: mem}, nil
}

// ParseMemory 把 "2Gi" / "512Mi" / "1g" 之类的写法解析成字节数。
func ParseMemory(v string) (int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, fmt.Errorf("内存为空")
	}
	m := memRe.FindStringSubmatch(v)
	if m == nil {
		return 0, fmt.Errorf("无法解析内存写法: %q", v)
	}
	num, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("无法解析内存数值: %q", v)
	}
	unit := strings.ToLower(m[2])
	mult := float64(1)
	switch unit {
	case "", "b":
		mult = 1
	case "k", "kb", "ki":
		mult = 1 << 10
	case "m", "mb", "mi":
		mult = 1 << 20
	case "g", "gb", "gi":
		mult = 1 << 30
	default:
		return 0, fmt.Errorf("未知内存单位: %q", unit)
	}
	return int64(num * mult), nil
}

// FormatMemory 把字节数写成 compose 认的写法（如 2g / 512m）。
func FormatMemory(n int64) string {
	if n <= 0 {
		return ""
	}
	if n >= 1<<30 {
		return fmt.Sprintf("%.1fg", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%dm", n/(1<<20))
}

// EnvValue 读取容器内某个环境变量的值（未设置时返回空串）。
//
// 用途：把「命令里写的是 $PGDATA 这种变量」解析成真实路径。
// 数据目录必须按真实路径捕获，否则导出的镜像里数据库是空的。
func (c *ControlPlane) EnvValue(ctx context.Context, containerName, name string) string {
	out, err := run(ctx, c.bin(), "exec", containerName, "sh", "-lc",
		"printf '%s' \"${"+name+":-}\"")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// CopyTo 把宿主机上的一个文件或目录复制进容器。
//
// 语义与「挂载」保持近似：目录是把**内容**复制到目标路径（相当于 cp -a src/. dst/），
// 而不是把源目录整体塞进目标下面（那是 cp -a src dst/ 的效果）。
// 实现上绕了一圈：先 cp 到容器内临时目录，再 cp -a 到目标——因为 docker cp 对
// 「源目录 + 末尾点」的处理在各平台客户端上不一致，这样最稳。
func (c *ControlPlane) CopyTo(ctx context.Context, containerName, hostPath, target string) error {
	if strings.TrimSpace(hostPath) == "" || strings.TrimSpace(target) == "" {
		return fmt.Errorf("物料复制参数不完整（hostPath=%q target=%q）", hostPath, target)
	}
	if running, err := c.Running(ctx, containerName); err == nil && !running {
		return fmt.Errorf("容器 %s 不在运行状态，无法复制物料。docker logs 末尾:\n%s",
			containerName, c.Logs(ctx, containerName, 20))
	}
	info, err := os.Stat(hostPath)
	if err != nil {
		return fmt.Errorf("物料路径不可读: %w", err)
	}

	if !info.IsDir() {
		// 文件：先把父目录建好，再直接复制到目标路径。
		parent := path.Dir(target)
		if _, err := run(ctx, c.bin(), "exec", containerName, "sh", "-lc",
			"mkdir -p "+shellQuote(parent)); err != nil {
			return fmt.Errorf("在容器 %s 创建目录 %s 失败: %w", containerName, parent, err)
		}
		if _, err := run(ctx, c.bin(), "cp", hostPath, containerName+":"+target); err != nil {
			return fmt.Errorf("复制物料到容器 %s:%s 失败: %w", containerName, target, err)
		}
		return nil
	}

	tmp := fmt.Sprintf("/tmp/envgear-cp-%d", time.Now().UnixNano())
	if _, err := run(ctx, c.bin(), "cp", hostPath, containerName+":"+tmp); err != nil {
		return fmt.Errorf("把物料暂存到容器 %s:%s 失败: %w", containerName, tmp, err)
	}
	script := fmt.Sprintf("mkdir -p %s && cp -a %s/. %s/ && rm -rf %s",
		shellQuote(target), shellQuote(tmp), shellQuote(target), shellQuote(tmp))
	if _, err := run(ctx, c.bin(), "exec", containerName, "sh", "-lc", script); err != nil {
		return fmt.Errorf("把物料铺开到容器 %s:%s 失败: %w", containerName, target, err)
	}
	return nil
}

// shellQuote 用单引号包裹一段路径，供容器内 sh 使用。
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Snapshot 把一个容器提交成镜像，用于 stage 级回滚点。
func (c *ControlPlane) Snapshot(ctx context.Context, containerName, tag string) error {
	if _, err := run(ctx, c.bin(), "commit", containerName, tag); err != nil {
		return fmt.Errorf("docker commit %s -> %s 失败: %w", containerName, tag, err)
	}
	return nil
}

// HealthStatus 返回容器的健康状态；没有配置 healthcheck 时返回空串。
func (c *ControlPlane) HealthStatus(ctx context.Context, name string) string {
	out, err := run(ctx, c.bin(), "inspect", "--format", "{{if .State.Health}}{{.State.Health.Status}}{{end}}", name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// ImageExists 判断本地是否已有某个镜像。
func (c *ControlPlane) ImageExists(ctx context.Context, image string) bool {
	if image == "" {
		return false
	}
	_, err := run(ctx, c.bin(), "image", "inspect", "--format", "{{.Id}}", image)
	return err == nil
}

// Rollback 把某个服务回滚到指定快照镜像。
//
// 做法是改 compose 里的 image 再 force-recreate 单个服务：这样 compose 的元数据不丢，
// 也不会留下孤儿容器。物料是只读挂载，重建后依然可用。
//
// 这里有两道护栏，都是踩过坑之后加的：
//   - 回滚前先确认快照镜像真的在本地。compose 的 force-recreate 会**先删旧容器再建新的**，
//     如果镜像不存在，结果就是「容器没了」——之后所有探针都会报 No such container，
//     整条链会以最没有信息量的方式失败。
//   - 重建后再确认容器在跑；不在跑就用原镜像回滚这次回滚，保证调用方拿到的是一个
//     「可用的环境」，而不是一个空洞。
func (c *ControlPlane) Rollback(ctx context.Context, topo Topology, service, image string) error {
	idx := -1
	for i := range topo.Services {
		if topo.Services[i].Name == service {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("拓扑里没有服务 %s", service)
	}
	if !c.ImageExists(ctx, image) {
		return fmt.Errorf("快照镜像 %s 不在本地，跳过回滚（容器保持原样）", image)
	}

	origImage := topo.Services[idx].Image
	recreate := func(img string) error {
		t := topo
		t.Services = append([]Service(nil), topo.Services...)
		t.Services[idx].Image = img
		if _, err := c.writeCompose(t); err != nil {
			return err
		}
		path := c.composePath(t)
		if _, err := run(ctx, c.bin(), "compose", "-p", t.Project, "-f", path,
			"up", "-d", "--no-deps", "--force-recreate", service); err != nil {
			return fmt.Errorf("compose up 服务 %s（镜像 %s）失败: %w", service, img, err)
		}
		return nil
	}

	if err := recreate(image); err != nil {
		// 回滚失败：尽力把容器恢复到原镜像，别留下「容器已被删掉」的死状态。
		if rerr := recreate(origImage); rerr != nil {
			return fmt.Errorf("%v；且用原镜像恢复也失败: %w", err, rerr)
		}
		return err
	}

	name := ContainerName(topo.Project, service)
	if running, rerr := c.Running(ctx, name); rerr == nil && running {
		return nil
	}
	if rerr := recreate(origImage); rerr != nil {
		return fmt.Errorf("回滚后容器 %s 未运行，且用原镜像恢复失败: %w", name, rerr)
	}
	return fmt.Errorf("回滚后容器 %s 未运行，已用原镜像恢复", name)
}

// lastLines 取文本末尾若干行，用于把 compose 的报错摘要带出来。
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}

// UpFiles 用显式的 compose 文件列表启动一套服务（官方 docker 资产模式用）。
//
// 官方 compose 不在我们的产出目录里，文件由调用方给出；
// override 文件负责把 container_name 钉成我们的命名，否则探针无法寻址。
func (c *ControlPlane) UpFiles(ctx context.Context, project string, files []string) error {
	if len(files) == 0 {
		return fmt.Errorf("没有可用的 compose 文件")
	}
	args := []string{"compose", "-p", project}
	for _, f := range files {
		args = append(args, "-f", f)
	}
	args = append(args, "up", "-d", "--build", "--remove-orphans")
	out, err := run(ctx, c.bin(), args...)
	if err != nil {
		return fmt.Errorf("docker compose up（官方资产）失败: %w\n%s", err, lastLines(out, 30))
	}
	return nil
}

// DownFiles 用显式的 compose 文件列表回收容器。
func (c *ControlPlane) DownFiles(ctx context.Context, project string, files []string) error {
	if len(files) == 0 {
		return nil
	}
	args := []string{"compose", "-p", project}
	for _, f := range files {
		args = append(args, "-f", f)
	}
	args = append(args, "down", "--volumes", "--remove-orphans")
	if _, err := run(ctx, c.bin(), args...); err != nil {
		return fmt.Errorf("docker compose down（官方资产）失败: %w", err)
	}
	return nil
}

// PortMap 返回容器内端口 → 宿主机端口的映射。
//
// 端口是 compose 起容器时才分配的（host_port=0 表示随机），所以「用户该访问哪个
// 宿主机地址」只有启动之后才可能知道——规划期永远写不出来，必须由内核回填。
func (c *ControlPlane) PortMap(ctx context.Context, containerName string) (map[int]int, error) {
	out, err := run(ctx, c.bin(), "port", containerName)
	if err != nil {
		return nil, fmt.Errorf("读取容器 %s 的端口映射失败: %w", containerName, err)
	}
	pm := map[int]int{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// 形如：8000/tcp -> 0.0.0.0:36955
		parts := strings.SplitN(line, "->", 2)
		if len(parts) != 2 {
			continue
		}
		cPort := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(parts[0]), "/tcp"))
		hostPart := strings.TrimSpace(parts[1])
		if i := strings.LastIndex(hostPart, ":"); i >= 0 {
			hostPart = hostPart[i+1:]
		}
		cNum, err1 := strconv.Atoi(strings.TrimSuffix(cPort, "/udp"))
		hNum, err2 := strconv.Atoi(hostPart)
		if err1 == nil && err2 == nil {
			pm[cNum] = hNum
		}
	}
	return pm, nil
}

// Down 停止并删除本次任务的全部容器与网络。
func (c *ControlPlane) Down(ctx context.Context, topo Topology) error {
	path := c.composePath(topo)
	if _, err := os.Stat(path); err != nil {
		// 没有 compose 文件时按容器名兜底清理。
		for _, s := range topo.Services {
			_, _ = run(ctx, c.bin(), "rm", "-f", s.Name)
		}
		return nil
	}
	if _, err := run(ctx, c.bin(), "compose", "-p", topo.Project, "-f", path, "down", "--volumes", "--remove-orphans"); err != nil {
		return fmt.Errorf("docker compose down 失败: %w", err)
	}
	return nil
}

// RemoveImages 删除指定的本地镜像（快照）。
func (c *ControlPlane) RemoveImages(ctx context.Context, tags []string) []string {
	var failed []string
	for _, t := range tags {
		if t == "" {
			continue
		}
		if _, err := run(ctx, c.bin(), "rmi", "-f", t); err != nil {
			failed = append(failed, t)
		}
	}
	return failed
}

// ListImages 返回本地镜像名（repo:tag），跳过 <none>:<none>。
func (c *ControlPlane) ListImages(ctx context.Context) []string {
	out, err := run(ctx, c.bin(), "images", "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return nil
	}
	var list []string
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" || strings.HasPrefix(name, "<none>") {
			continue
		}
		list = append(list, name)
	}
	return list
}

// ListNetworks 返回本地网络名。
func (c *ControlPlane) ListNetworks(ctx context.Context) []string {
	out, err := run(ctx, c.bin(), "network", "ls", "--format", "{{.Name}}")
	if err != nil {
		return nil
	}
	var list []string
	for _, line := range strings.Split(out, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			list = append(list, name)
		}
	}
	return list
}

// ListContainers 返回全部容器名（含已停止）。
func (c *ControlPlane) ListContainers(ctx context.Context) []string {
	out, err := run(ctx, c.bin(), "ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		return nil
	}
	var list []string
	for _, line := range strings.Split(out, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			list = append(list, name)
		}
	}
	return list
}

// RemoveImagesByPrefix 删除名字以 prefix 开头的镜像，返回删除失败的名字。
func (c *ControlPlane) RemoveImagesByPrefix(ctx context.Context, prefix string) []string {
	return c.RemoveImagesMatching(ctx, func(name string) bool { return strings.HasPrefix(name, prefix) })
}

// RemoveImagesMatching 删除满足 match 的镜像。
func (c *ControlPlane) RemoveImagesMatching(ctx context.Context, match func(string) bool) []string {
	var tags []string
	for _, name := range c.ListImages(ctx) {
		if match(name) {
			tags = append(tags, name)
		}
	}
	return c.RemoveImages(ctx, tags)
}

// RemoveNetworksByPrefix 删除名字以 prefix 开头的网络。
func (c *ControlPlane) RemoveNetworksByPrefix(ctx context.Context, prefix string) []string {
	var failed []string
	for _, name := range c.ListNetworks(ctx) {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if _, err := run(ctx, c.bin(), "network", "rm", name); err != nil {
			failed = append(failed, name)
		}
	}
	return failed
}

// RemoveContainersByPrefix 删除名字以 prefix 开头的容器。
func (c *ControlPlane) RemoveContainersByPrefix(ctx context.Context, prefix string) []string {
	var failed []string
	for _, name := range c.ListContainers(ctx) {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if err := c.RemoveContainer(ctx, name); err != nil {
			failed = append(failed, name)
		}
	}
	return failed
}

// Running 判断容器是否在运行。
func (c *ControlPlane) Running(ctx context.Context, name string) (bool, error) {
	out, err := run(ctx, c.bin(), "inspect", "-f", "{{.State.Running}}", name)
	if err != nil {
		return false, fmt.Errorf("检查容器 %s 失败: %w", name, err)
	}
	return strings.TrimSpace(out) == "true", nil
}

// Available 判断 docker 是否可用。
func (c *ControlPlane) Available(ctx context.Context) error {
	if _, err := run(ctx, c.bin(), "version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("docker 不可用: %w", err)
	}
	return nil
}

// EnsureImage 保证镜像在本地可用。
//
// 拉取顺序固定为：本地 → 官方 → 加速器。
//   - 本地已有：直接用
//   - 官方能拉：拉官方（标准名，无需 tag 回写）
//   - 官方失败：再试加速器，成功后 tag 回标准名
//
// 这样「加速器」只是官方失败后的兜底，而不是唯一入口；
// 失败时把两次尝试的原因都报出来，便于判断是网络问题还是镜像名写错。
func (c *ControlPlane) EnsureImage(ctx context.Context, image, mirror string) error {
	return c.EnsureImageWithTimeout(ctx, image, mirror, 0)
}

// EnsureImageWithTimeout 与 EnsureImage 相同，但给**单次 pull** 一个硬上限。
//
// timeout<=0 时用默认值（15 分钟）。这个上限是必要的：docker pull 遇到不通的
// registry 会长时间挂住而不报错，没有上限时整条流水线会静默卡死。
func (c *ControlPlane) EnsureImageWithTimeout(ctx context.Context, image, mirror string, timeout time.Duration) error {
	if image == "" {
		return fmt.Errorf("镜像名为空")
	}
	if _, err := run(ctx, c.bin(), "image", "inspect", image); err == nil {
		return nil // 本地已有
	}
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}

	var failures []string

	if _, err := c.pullWithTimeout(ctx, image, timeout); err == nil {
		return nil // 官方源拉取成功
	} else {
		failures = append(failures, fmt.Sprintf("官方源 %s: %v", image, err))
	}

	if mirror == "" {
		return fmt.Errorf("无法获取镜像 %s（未配置镜像加速器 tools.runtime.image_mirror）：%s",
			image, strings.Join(failures, "；"))
	}

	mirrorRef := mirrorImageRef(mirror, image)
	if _, err := c.pullWithTimeout(ctx, mirrorRef, timeout); err != nil {
		failures = append(failures, fmt.Sprintf("加速器 %s: %v", mirrorRef, err))
		return fmt.Errorf("无法获取镜像 %s：%s", image, strings.Join(failures, "；"))
	}
	if mirrorRef != image {
		if _, err := run(ctx, c.bin(), "tag", mirrorRef, image); err != nil {
			return fmt.Errorf("镜像已从加速器拉到 %s，但标记为 %s 失败: %w", mirrorRef, image, err)
		}
	}
	return nil
}

// pullWithTimeout 在独立超时下执行一次 docker pull。
//
// 超时后 exec.CommandContext 会杀掉 CLI 进程；真正的下载由 daemon 做，
// 可能仍在后台继续——但至少这条流水线不会无限期等下去。
func (c *ControlPlane) pullWithTimeout(ctx context.Context, ref string, timeout time.Duration) (string, error) {
	pullCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := run(pullCtx, c.bin(), "pull", ref)
	if err != nil {
		if pullCtx.Err() == context.DeadlineExceeded {
			return out, fmt.Errorf("拉取超过 %s 未完成（registry 可能不可达）", timeout.Round(time.Second))
		}
		return out, err
	}
	return out, nil
}

// mirrorImageRef 把标准镜像名映射成加速器上的引用。
// 官方镜像（不含 "/"）需要补 library/ 前缀。
func mirrorImageRef(mirror, image string) string {
	m := strings.TrimRight(mirror, "/")
	if strings.Contains(image, "/") {
		return m + "/" + image
	}
	return m + "/library/" + image
}

// run 执行一条 docker 命令并返回合并输出。
// ExitCode 返回一个已退出容器的退出码；容器仍在运行或不存在时 ok=false。
func (c *ControlPlane) ExitCode(ctx context.Context, name string) (int, bool) {
	out, err := run(ctx, c.bin(), "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", name)
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(out)
	if len(fields) != 2 || fields[0] != "exited" {
		return 0, false
	}
	n, convErr := strconv.Atoi(fields[1])
	if convErr != nil {
		return 0, false
	}
	return n, true
}

// BuildAndUp 用给定的 compose 文件构建并启动一套服务（用于验证导出的产物）。
//
// 与 Prepare 的区别：这里用 `--build`，因为导出的 compose 用 `build:` 指向 Dockerfile，
// 需要先把镜像构建出来。返回 docker 的输出，便于失败时定位是哪一层出错。
func (c *ControlPlane) BuildAndUp(ctx context.Context, project, composeFile string) (string, error) {
	// --progress=plain 是 compose 的**全局**参数（必须放在子命令前），
	// 用它才能拿到「哪一条 RUN 失败」的可解析日志（默认的 tty 进度不是逐行可读的）。
	args := []string{"compose", "--progress=plain", "-p", project, "-f", composeFile,
		"up", "-d", "--build", "--remove-orphans"}
	out, err := run(ctx, c.bin(), args...)
	if err != nil {
		return out, fmt.Errorf("docker %s 失败: %w；输出: %s",
			strings.Join(args, " "), err, clip(out, 6000))
	}
	return out, nil
}

// -----------------------------------------------------------------------------
// 单容器产物：不需要 compose 的构建与运行
// -----------------------------------------------------------------------------

// BuildImage 用给定的构建上下文构建一个镜像。
//
// noNetwork 为 true 时加 `--network=none`：比赛规则要求构建阶段也不能假设联网，
// 用它可以在交付前把「偷偷联网装依赖」的 Dockerfile 直接拦下来。
func (c *ControlPlane) BuildImage(ctx context.Context, contextDir, tag, dockerfile string,
	noNetwork bool, timeout time.Duration) (string, error) {
	if strings.TrimSpace(contextDir) == "" {
		return "", fmt.Errorf("构建上下文为空")
	}
	if strings.TrimSpace(tag) == "" {
		return "", fmt.Errorf("镜像标签为空")
	}
	args := []string{"build", "-t", tag}
	if dockerfile != "" {
		args = append(args, "-f", dockerfile)
	}
	if noNetwork {
		args = append(args, "--network=none")
	}
	args = append(args, contextDir)

	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := run(bctx, c.bin(), args...)
	if err != nil {
		if bctx.Err() == context.DeadlineExceeded {
			return out, fmt.Errorf("docker build 超过 %s 未完成", timeout)
		}
		return out, fmt.Errorf("docker build 失败: %w", err)
	}
	return out, nil
}

// BindMount 是单容器运行时的一个只读/读写绑定。
type BindMount struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
}

// RunSpec 是单容器启动参数。
type RunSpec struct {
	Name       string
	Image      string
	WorkDir    string
	Env        map[string]string
	Entrypoint []string
	Command    []string
	Mounts     []BindMount
	NoNetwork  bool
	AutoRemove bool
}

// RunDetached 启动一个后台容器（用于单容器导出验证）。
func (c *ControlPlane) RunDetached(ctx context.Context, spec RunSpec) error {
	if strings.TrimSpace(spec.Image) == "" {
		return fmt.Errorf("镜像为空")
	}
	if spec.Name != "" {
		_ = c.RemoveContainer(ctx, spec.Name)
	}
	args := []string{"run", "-d"}
	if spec.Name != "" {
		args = append(args, "--name", spec.Name)
	}
	if spec.AutoRemove {
		args = append(args, "--rm")
	}
	if spec.NoNetwork {
		args = append(args, "--network", "none")
	}
	if spec.WorkDir != "" {
		args = append(args, "-w", spec.WorkDir)
	}
	for _, k := range sortedEnvKeys(spec.Env) {
		args = append(args, "-e", k+"="+spec.Env[k])
	}
	for _, m := range spec.Mounts {
		if m.HostPath == "" || m.ContainerPath == "" {
			continue
		}
		v := m.HostPath + ":" + m.ContainerPath
		if m.ReadOnly {
			v += ":ro"
		}
		args = append(args, "-v", v)
	}
	if len(spec.Entrypoint) > 0 {
		args = append(args, "--entrypoint", spec.Entrypoint[0])
	}
	args = append(args, spec.Image)
	if len(spec.Entrypoint) > 1 {
		args = append(args, spec.Entrypoint[1:]...)
	}
	if len(spec.Command) > 0 {
		args = append(args, spec.Command...)
	}
	out, err := run(ctx, c.bin(), args...)
	if err != nil {
		return fmt.Errorf("docker run 失败: %w；输出: %s", err, clip(out, 2000))
	}
	return nil
}

// ExecContainer 在容器内执行命令并返回合并输出与退出码。
//
// 它用于导出验证与调度器的只读检查：非零退出码是正常观测，不是 Go error。
func (c *ControlPlane) ExecContainer(ctx context.Context, name, cmd string, timeout time.Duration) (string, int, error) {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ectx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(ectx, c.bin(), "exec", name, "sh", "-lc", cmd)
	out, err := command.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if ectx.Err() == context.DeadlineExceeded {
		return text, -1, fmt.Errorf("docker exec 超过 %s 未完成", timeout)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return text, exitErr.ExitCode(), nil
		}
		return text, -1, fmt.Errorf("docker exec 无法执行（容器 %s 可能未运行）: %w", name, err)
	}
	return text, 0, nil
}

// RemoveContainer 删除容器（不存在时忽略）。
func (c *ControlPlane) RemoveContainer(ctx context.Context, name string) error {
	out, err := run(ctx, c.bin(), "rm", "-f", name)
	if err != nil && !strings.Contains(strings.ToLower(out), "no such container") {
		return err
	}
	return nil
}

func sortedEnvKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CopyFrom 把容器里的一个目录/文件复制到宿主机（导出时捕获派生目录用）。
func (c *ControlPlane) CopyFrom(ctx context.Context, containerName, srcInContainer, dstOnHost string) error {
	if _, err := run(ctx, c.bin(), "cp", containerName+":"+srcInContainer, dstOnHost); err != nil {
		return fmt.Errorf("docker cp %s:%s -> %s 失败: %w", containerName, srcInContainer, dstOnHost, err)
	}
	return nil
}

// DownFile 用给定的 compose 文件回收一套服务。
func (c *ControlPlane) DownFile(ctx context.Context, project, composeFile string) error {
	_, err := run(ctx, c.bin(), "compose", "-p", project, "-f", composeFile,
		"down", "--volumes", "--remove-orphans")
	return err
}

func run(ctx context.Context, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text == "" {
			return text, fmt.Errorf("%s %s 失败: %w", bin, strings.Join(args, " "), err)
		}
		return text, fmt.Errorf("%s %s 失败: %w; 输出: %s", bin, strings.Join(args, " "), err, clip(text, 800))
	}
	return text, nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
