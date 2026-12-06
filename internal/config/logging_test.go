package config

import "testing"

func TestLoggingDefaultsAndOverrides(t *testing.T) {
	var c LoggingConfig
	if c.WorkerCmdLogsValue() != "failures" {
		t.Errorf("worker_cmd_logs 默认应为 failures，实际 %q", c.WorkerCmdLogsValue())
	}
	if c.MaxCmdBytesValue() != 1<<20 {
		t.Errorf("max_cmd_output_bytes 默认应为 1 MiB，实际 %d", c.MaxCmdBytesValue())
	}
	if !c.KeepEvidence() || !c.KeepPlannerTranscript() || !c.KeepWorkerTranscripts() {
		t.Error("日志保留开关默认应为 true")
	}

	full := "full"
	zero := int64(0)
	no := false
	c = LoggingConfig{
		WorkerCmdLogs:       full,
		MaxCmdOutputBytes:   &zero,
		Evidence:            &no,
		PlannerTranscript:   &no,
		WorkerTranscripts:   &no,
		SchedulerContext:    &no,
		SupervisorArtifacts: &no,
	}
	if c.WorkerCmdLogsValue() != "full" {
		t.Errorf("显式 full 未生效: %q", c.WorkerCmdLogsValue())
	}
	if c.MaxCmdBytesValue() != 0 {
		t.Errorf("显式 0 应表示不限制，实际 %d", c.MaxCmdBytesValue())
	}
	if c.KeepEvidence() || c.KeepPlannerTranscript() || c.KeepWorkerTranscripts() ||
		c.KeepSchedulerContext() || c.KeepSupervisorArtifacts() {
		t.Error("显式 false 未生效")
	}
}
