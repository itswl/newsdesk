package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// status 的重启提示、stop/run 的停止提示按调度器实际的托管方式给（#4、#6）。
//
// 由单元托管的机器上照「newsdesk stop && newsdesk schedule -d」做一遍，新进程会
// 脱离单元监管，下次开机单元再拉起一个实例，两者只靠单实例锁互斥；照
// 「newsdesk stop」做一遍，SIGTERM 是干净退出、Restart=on-failure 不拉起，流水线
// 停到下次开机。所以判据是「进程在不在 newsdesk.service 里」，读不到就退回现文案。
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
				t.Fatalf("重启提示 = %q，期望 %q", got, want)
			}
			wantStop := "newsdesk stop"
			if c.unit {
				wantStop = "systemctl --user stop newsdesk.service"
			}
			if got := stopHintFor(unitHosted(c.cgroup)); got != wantStop {
				t.Fatalf("停止提示 = %q，期望 %q", got, wantStop)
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
		t.Fatalf("读不到 cgroup 时重启提示 = %q，期望 %q", got, want)
	}
	if got, want := stopHint(dead), "newsdesk stop"; got != want {
		t.Fatalf("读不到 cgroup 时停止提示 = %q，期望 %q", got, want)
	}
}

const (
	unitCgroup    = "0::/user.slice/user-1000.slice/user@1000.service/app.slice/newsdesk.service\n"
	outsideCgroup = "0::/user.slice/user-1000.slice/user@1000.service/session.slice/session-12.scope\n"
)

// TestHelperProcess 是 stop 测试里那个「调度器」：什么都不做，等 stdin 关掉再退
// （父进程没了它就跟着没，不会留孤儿）。只有设了环境变量才真的挂住，平时跑套件
// 直接返回。
func TestHelperProcess(t *testing.T) {
	if os.Getenv("NEWSDESK_TEST_HELPER") != "1" {
		return
	}
	_, _ = os.Stdin.Read(make([]byte, 1))
	os.Exit(0)
}

// fakeScheduler 起一个活着的子进程当调度器，pid 写进临时仓库根的 pid 文件，
// /proc 换成临时目录：cmdline 说是本机调度器、cgroup 按 cgroup 参数给。
// stop 的每一步判断（活着、是本机调度器、在不在单元里）都从这里读，
// 不需要真的有进程跑在 newsdesk.service 里。
func fakeScheduler(t *testing.T, cgroup string) (*exec.Cmd, string) {
	t.Helper()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "prompts", "ai-news.md"), []byte("# news\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEWSDESK_ROOT", root)

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "NEWSDESK_TEST_HELPER=1")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = r
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r.Close()
	// 子进程死了要有人收尸：不收的话它一直是僵尸，kill(pid, 0) 照样成功，
	// stop 会以为它 10 秒都没退。顺便在测试结束时兜底清掉。
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = w.Close()
		_ = cmd.Process.Kill()
		<-done
	})
	pid := cmd.Process.Pid
	if err := os.WriteFile(pidPath(root), []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	proc := t.TempDir()
	dir := filepath.Join(proc, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte("/home/u/newsdesk/bin/newsdesk\x00schedule\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup), 0o644); err != nil {
		t.Fatal(err)
	}
	procRoot = proc
	t.Cleanup(func() { procRoot = "/proc" })
	return cmd, root
}

// 调度器由单元托管时 stop 不发信号、以非零退出码结束、指对命令（#6）。
//
// 三样缺一不可：发了信号，单元不会拉起，流水线停到下次开机；退出码是 0，
// 「newsdesk stop && …」会接着往下跑；不指命令，人就自己去 kill。
// 也不能顺手清 pid 文件——调度器还在跑，那是它活着的凭据。
func TestStopRefusesUnitManagedScheduler(t *testing.T) {
	cmd, root := fakeScheduler(t, unitCgroup)

	err := cmdStop(context.Background(), nil)
	if err == nil {
		t.Fatal("单元托管的调度器上 stop 必须以错误结束（退出码非零）")
	}
	if !strings.Contains(err.Error(), "systemctl --user stop newsdesk.service") {
		t.Fatalf("拒绝理由没指对命令：%v", err)
	}
	if !alive(cmd.Process.Pid) {
		t.Fatal("stop 对单元托管的调度器发了信号")
	}
	if _, err := os.Stat(pidPath(root)); err != nil {
		t.Fatalf("拒绝时动了 pid 文件：%v", err)
	}

	// run 的拒绝文案走同一判法：指一条走得通的路
	err = cmdRun(context.Background(), []string{"ai"})
	if err == nil || !strings.Contains(err.Error(), "先 systemctl --user stop newsdesk.service，") {
		t.Fatalf("run 在单元托管的调度器运行时的提示 = %v，期望指 systemctl --user stop", err)
	}
	if !alive(cmd.Process.Pid) {
		t.Fatal("run 的拒绝把进程杀了")
	}
}

// 不在单元里的（schedule -d 起的）照旧发 SIGTERM、等它退出、退出码 0。
// 与上一个测试是同一个夹具、只换 cgroup：拒绝确实只看托管方式，不是别的条件蒙对的。
func TestStopSignalsDaemonOutsideUnit(t *testing.T) {
	cmd, _ := fakeScheduler(t, outsideCgroup)
	pid := cmd.Process.Pid

	if err := cmdStop(context.Background(), nil); err != nil {
		t.Fatalf("不在单元里的调度器 stop 应该成功：%v", err)
	}
	if alive(pid) {
		t.Fatalf("stop 返回成功但 pid %d 还活着", pid)
	}
}
