package scheduler

// 这里把「是否保留某类产物」集中成 RunState 的方法，避免每个写入点各自判断。
// 配置缺失时一律按保留处理：日志裁剪是显式优化，不能因为配置没写就丢 trace。

func (st *RunState) keepPlannerTranscript() bool {
	if st == nil || st.cfg == nil {
		return true
	}
	return st.cfg.Logging.KeepPlannerTranscript()
}

func (st *RunState) keepWorkerTranscripts() bool {
	if st == nil || st.cfg == nil {
		return true
	}
	return st.cfg.Logging.KeepWorkerTranscripts()
}

func (st *RunState) keepEvidence() bool {
	if st == nil || st.cfg == nil {
		return true
	}
	return st.cfg.Logging.KeepEvidence()
}

func (st *RunState) keepSchedulerContext() bool {
	if st == nil || st.cfg == nil {
		return true
	}
	return st.cfg.Logging.KeepSchedulerContext()
}

func (st *RunState) keepSupervisorArtifacts() bool {
	if st == nil || st.cfg == nil {
		return true
	}
	return st.cfg.Logging.KeepSupervisorArtifacts()
}
