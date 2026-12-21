package container

import (
	"context"
	"strings"
	"testing"
)

// contextForTest 给不依赖 docker 的用例一个上下文。
func contextForTest() context.Context { return context.Background() }

// 常驻命令必须是「绝对路径 + 覆写 entrypoint」。
//
// 旧实现只写 command: ["sleep","infinity"]，在 ENTRYPOINT 是 sh 的镜像上会被拼成
// `sh sleep infinity`，sh 把 sleep 当脚本名，报 "sh: 0: cannot open sleep: No such file"。
func TestKeepAliveFromPathUsesAbsoluteBinary(t *testing.T) {
	cases := []struct {
		path    string
		wantEP  string
		wantCmd []string
	}{
		{"/bin/sleep", "/bin/sleep", []string{"infinity"}},
		{"/usr/bin/sleep", "/usr/bin/sleep", []string{"infinity"}},
		{"/bin/tail", "/bin/tail", []string{"-f", "/dev/null"}},
		{"/usr/bin/tail", "/usr/bin/tail", []string{"-f", "/dev/null"}},
	}
	for _, c := range cases {
		spec := keepAliveFromPath(c.path)
		if spec == nil {
			t.Fatalf("%s 应映射成候选命令", c.path)
		}
		if len(spec.Entrypoint) != 1 || spec.Entrypoint[0] != c.wantEP {
			t.Errorf("%s 的 entrypoint 应为绝对路径 %s，实际 %v", c.path, c.wantEP, spec.Entrypoint)
		}
		if strings.Join(spec.Command, " ") != strings.Join(c.wantCmd, " ") {
			t.Errorf("%s 的 command 不对: %v", c.path, spec.Command)
		}
		if strings.TrimSpace(spec.Label) == "" {
			t.Errorf("%s 缺少可读标签", c.path)
		}
	}
}

// 探测不到任何二进制（distroless / scratch）时返回 nil，表示「不要注入」。
func TestKeepAliveFromPathUnknown(t *testing.T) {
	for _, p := range []string{"", "   ", "/bin/nonexistent", "sleep"} {
		if spec := keepAliveFromPath(p); spec != nil {
			t.Errorf("%q 不应映射出候选命令，实际 %+v", p, spec)
		}
	}
}

// buildCompose 不再自己写死 sleep：常驻命令由 Prepare 探测后填进 Service。
func TestBuildComposeDoesNotInjectSleep(t *testing.T) {
	topo := Topology{
		Project: "proj",
		Network: "env",
		Services: []Service{
			{Name: "app", Image: "debian:11"},
		},
	}
	f := buildCompose(topo)
	svc := f.Services["app"]
	if len(svc.Command) != 0 || len(svc.Entrypoint) != 0 {
		t.Errorf("没有显式命令时 buildCompose 不应注入任何东西，实际 entrypoint=%v command=%v",
			svc.Entrypoint, svc.Command)
	}
}

// Service 上显式给的 entrypoint / command 要原样透传。
func TestBuildComposeCarriesEntrypoint(t *testing.T) {
	topo := Topology{
		Project: "proj",
		Network: "env",
		Services: []Service{
			{Name: "app", Image: "debian:11",
				Entrypoint: []string{"/bin/sleep"}, Command: []string{"infinity"}},
		},
	}
	svc := buildCompose(topo).Services["app"]
	if len(svc.Entrypoint) != 1 || svc.Entrypoint[0] != "/bin/sleep" {
		t.Errorf("entrypoint 应透传，实际 %v", svc.Entrypoint)
	}
	if len(svc.Command) != 1 || svc.Command[0] != "infinity" {
		t.Errorf("command 应透传，实际 %v", svc.Command)
	}
}

// applyKeepAlive 只处理「没有命令」的服务，显式命令一律不动。
func TestApplyKeepAliveSkipsExplicitCommand(t *testing.T) {
	cp := &ControlPlane{DockerBin: "docker-does-not-exist"}
	topo := &Topology{
		Services: []Service{
			{Name: "app", Image: "debian:11", Command: []string{"/bin/sh", "-c", "run"}},
		},
	}
	cp.applyKeepAlive(contextForTest(), topo)
	if len(topo.Services[0].Entrypoint) != 0 {
		t.Errorf("显式命令的服务不该被改写，实际 entrypoint=%v", topo.Services[0].Entrypoint)
	}
	if len(topo.Services[0].Command) != 3 {
		t.Errorf("显式命令的服务 command 不该变，实际 %v", topo.Services[0].Command)
	}
}

// 探测失败（这里用不存在的 docker 二进制模拟）时不注入，退回继承镜像入口。
func TestApplyKeepAliveFallsBackWhenProbeFails(t *testing.T) {
	var logs []string
	cp := &ControlPlane{
		DockerBin: "docker-does-not-exist",
		Logf:      func(f string, a ...any) { logs = append(logs, f) },
	}
	topo := &Topology{Services: []Service{{Name: "app", Image: "scratch:latest"}}}
	cp.applyKeepAlive(contextForTest(), topo)

	if len(topo.Services[0].Entrypoint) != 0 || len(topo.Services[0].Command) != 0 {
		t.Errorf("探测失败时不该注入命令，实际 entrypoint=%v command=%v",
			topo.Services[0].Entrypoint, topo.Services[0].Command)
	}
	if len(logs) == 0 {
		t.Error("探测失败时应记一条日志说明")
	}
}
