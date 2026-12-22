package main

import "testing"

// status 的重启提示按调度器实际的托管方式给（#4）。
//
// 由单元托管的机器上照「newsdesk stop && newsdesk schedule -d」做一遍，新进程会
// 脱离单元监管，下次开机单元再拉起一个实例，两者只靠单实例锁互斥。所以判据是
// 「进程在不在 newsdesk.service 里」，读不到就退回现文案。
func TestUnitHosted(t *testing.T) {
	cases := []struct {
		name   string
		cgroup string
		unit   bool
	}{
		{"systemd 用户单元（v2，本机实测形状）",
			"0::/user.slice/user-1000.slice/user@1000.service/app.slice/newsdesk.service\n", true},
		{"schedule -d 从登录会话起的（v2）",
			"0::/user.slice/user-1000.slice/user@1000.service/session.slice/session-12.scope\n", false},
		{"schedule -d 从别的单元里的会话起的（v2）",
			"0::/user.slice/user-1000.slice/user@1000.service/app.slice/opencode.service\n", false},
		{"v1 多层级，其中一层在单元里",
			"12:pids:/user.slice/user-1000.slice/user@1000.service/app.slice/newsdesk.service\n" +
				"11:memory:/user.slice/user-1000.slice/user@1000.service/app.slice/newsdesk.service\n", true},
		{"单元名只是前缀相同",
			"0::/user.slice/user-1000.slice/user@1000.service/app.slice/newsdesk.service-x.service\n", false},
		{"路径里带 newsdesk 但不是单元",
			"0::/user.slice/user-1000.slice/user@1000.service/app.slice/foo.slice/newsdesk.slice/scope.scope\n", false},
		{"读到了但没有行",
			"", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := unitHosted(c.cgroup); got != c.unit {
				t.Fatalf("unitHosted = %v，期望 %v", got, c.unit)
			}
			want := "newsdesk stop && newsdesk schedule -d"
			if c.unit {
				want = "systemctl --user restart newsdesk.service"
			}
			if got := hintFor(unitHosted(c.cgroup)); got != want {
				t.Fatalf("提示 = %q，期望 %q", got, want)
			}
		})
	}
}

// 读不到 /proc/<pid>/cgroup（非 Linux，或进程刚退出）不是「在单元里」：
// 这时退回现文案，不能凭空指一条 systemctl 命令。
func TestRestartHintWhenProcUnreadable(t *testing.T) {
	// 1<<30 超出任何 Linux 的 pid_max（64 位上限 4194304），/proc 下必不存在
	dead := 1 << 30
	if managedByUnit(dead) {
		t.Fatal("不存在的 pid 不该判成单元托管")
	}
	if got, want := restartHint(dead), "newsdesk stop && newsdesk schedule -d"; got != want {
		t.Fatalf("读不到 cgroup 时提示 = %q，期望 %q", got, want)
	}
}
