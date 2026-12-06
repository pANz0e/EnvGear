package scheduler

import (
	"envgear/internal/config"
	"envgear/internal/tools"
)

// buildToolEnv 构造规划期/阶段修复期共用的工具环境。
//
// 工作根目录是任务工作目录：既能读写 workspace 里的东西（源码/PoC/下载物），
// 又能**只读**访问工作目录之外的绝对路径。写操作仍被限制在工作目录内。
func buildToolEnv(cfg *config.File, st *RunState) *tools.Env {
	root := st.WorkspaceDir
	if root == "" {
		root = st.OutDir
	}
	wt := cfg.Tools
	return &tools.Env{
		RootDir:      root,
		StagingDir:   st.StagingDir,
		AllowShell:   wt.AllowShellTools,
		AllowAbsRead: true,
		HTTP:         newHTTPClient(wt.WebFetch.MaxRedirects, wt.WebFetch.TimeoutS),
		DownloadHTTP: newHTTPClient(wt.WebFetch.MaxRedirects, wt.Download.TimeoutS),
		Limits: tools.Limits{
			MaxFetchBytes:      wt.WebFetch.MaxBytes,
			MaxTotalFetchBytes: wt.WebFetch.MaxTotalBytes,
			MaxDownloadBytes:   wt.Download.MaxBytes,
			MaxReadBytes:       wt.FS.ReadMaxBytes,
			MaxListItems:       wt.FS.ListMaxItems,
			GrepMaxHits:        wt.FS.GrepMaxHits,
			GrepMaxFileBytes:   int64(wt.FS.GrepMaxFileM) << 20,
			MaxRedirects:       wt.WebFetch.MaxRedirects,
			UserAgent:          wt.WebFetch.UserAgent,
			DenyPrivate:        wt.WebFetch.DenyPrivateEnabled(),
		},
	}
}
