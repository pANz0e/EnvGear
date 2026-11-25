package scheduler

import (
	"fmt"
	"os"
	"path/filepath"

	"envgear/internal/contracts"

	"gopkg.in/yaml.v3"
)

// 计划的落盘与版本管理。
//
// 为什么需要单独一个文件：计划会在**流水线中途变化**。重规划会替换掉一部分
// stage，但 planner 阶段只写过一次 plan.json；如果不重写，磁盘上的计划和真正
// 跑完的计划就不一致——离线入口（例如 reexport）会读到旧计划，导出时推不出
// 正确的容器启动顺序、也看不到重规划补出来的 stage。
//
// 规则：
//   - 每次写都先备份上一版到 plans/plan-r<N>.json|yaml；
//   - 写入时 revision 自增，报告里能看出「这是第几版」。

// planFiles 是计划的两个落盘形态。
const (
	planJSONName = "plan.json"
	planYAMLName = "plan.yaml"
)

// writePlanFiles 把计划写成 JSON（机器读）与 YAML（人读）。
func writePlanFiles(dir string, plan *contracts.Plan) error {
	if plan == nil {
		return fmt.Errorf("计划为空")
	}
	if err := writeJSON(filepath.Join(dir, planJSONName), plan); err != nil {
		return err
	}
	raw, err := yaml.Marshal(plan)
	if err != nil {
		return fmt.Errorf("序列化 plan.yaml 失败: %w", err)
	}
	return writeText(filepath.Join(dir, planYAMLName), string(raw))
}

// backupPlan 把当前的 plan.json / plan.yaml 复制到 plans/plan-r<N>.*。
//
// 找不到旧计划不算错误（首次规划时就是这种情况）。
func backupPlan(dir string, revision int) error {
	if revision <= 0 {
		revision = 1
	}
	srcJSON := filepath.Join(dir, planJSONName)
	rawJSON, err := os.ReadFile(srcJSON)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	backupDir := filepath.Join(dir, "plans")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return err
	}
	dstJSON := filepath.Join(backupDir, fmt.Sprintf("plan-r%d.json", revision))
	if err := os.WriteFile(dstJSON, rawJSON, 0o644); err != nil {
		return err
	}

	// YAML 版本尽力而为：它只是给人看的，缺了不影响正确性。
	if rawYAML, err := os.ReadFile(filepath.Join(dir, planYAMLName)); err == nil {
		_ = os.WriteFile(filepath.Join(backupDir, fmt.Sprintf("plan-r%d.yaml", revision)), rawYAML, 0o644)
	}
	return nil
}

// PersistPlanAfterReplan 在重规划之后把「当前生效的计划」落盘。
//
// 它会先备份旧版本，再 revision++ 后重写 plan.json / plan.yaml，
// 使磁盘上的计划与内存里真正在跑的计划保持一致。
func persistPlanAfterReplan(st *RunState) error {
	if st == nil || st.Plan == nil || st.OutDir == "" {
		return nil
	}
	if err := backupPlan(st.OutDir, st.Plan.Revision); err != nil {
		st.Log.Warn("备份上一版计划失败", "err", err)
	}
	st.Plan.Revision++
	if err := writePlanFiles(st.OutDir, st.Plan); err != nil {
		return err
	}
	st.Log.Info("计划已更新落盘", "revision", st.Plan.Revision, "dir", st.OutDir)
	return nil
}
