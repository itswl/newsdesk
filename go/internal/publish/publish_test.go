package publish

import "testing"

// state/ 进备份，但只进白名单里的几样。这份清单曾在重构里把 state 整个丢掉，恢复承诺
// 静默失效几个月（2026-12-07 迁移时发现桶里 state 停在 9 月）；同一天又差点把顺手放进
// state/ 的配置备份（带凭据）传进桶——所以钉住两件事：恢复要用的都在、别的一律不传。
func TestBackupKeepsScheduleButNothingElse(t *testing.T) {
	keep := backupKeep("state")
	if keep == nil {
		t.Fatal("state 必须在备份清单里")
	}
	for _, want := range []string{"schedule.json", "health.json", "publish/2026-12-07.html",
		"fetched-ai-2026-12-07.ok"} {
		if !keep(want) {
			t.Errorf("%s 应进备份", want)
		}
	}
	for _, gone := range []string{"sandbox.sb", "agent-settings.json", "agent-settings-danger.json",
		"scheduler.pid", "config.conf.bak-1765100000", "schedule.json.bak-migration", "notes.txt",
		"sub/fetched-x.ok"} {
		if keep(gone) {
			t.Errorf("%s 不在白名单里，不应进备份", gone)
		}
	}
	if backupKeep("data") != nil {
		t.Error("其他目录不需要过滤")
	}
}
