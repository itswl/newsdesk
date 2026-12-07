package publish

import "testing"

// state/ 进备份，但机器渲染的文件除外——换机器必须重新生成、带过去反而是错的。
// 这份清单曾在重构里把 state 整个丢掉，恢复承诺静默失效几个月（2026-12-07 迁移时
// 发现桶里 state 停在 9 月），所以钉住两件事：state 在清单里、机器渲染的文件不在。
func TestBackupKeepsScheduleButNotMachineRendered(t *testing.T) {
	keep := backupKeep("state")
	if keep == nil {
		t.Fatal("state 必须在备份清单里")
	}
	for _, want := range []string{"schedule.json", "health.json", "publish/2026-12-07.html"} {
		if !keep(want) {
			t.Errorf("%s 应进备份", want)
		}
	}
	for _, gone := range []string{"sandbox.sb", "agent-settings.json", "agent-settings-danger.json", "scheduler.pid"} {
		if keep(gone) {
			t.Errorf("%s 是机器渲染的，不应进备份", gone)
		}
	}
	if backupKeep("data") != nil {
		t.Error("其他目录不需要过滤")
	}
}
