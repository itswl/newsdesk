package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// daemonize 把自己重新拉起来跑在后台，然后父进程退出。
//
// 不用 nohup + & 是因为那只解决「关掉终端不被杀」，解决不了「输出去哪」和
// 「怎么停」——前者会把日志喷进终端或黑洞，后者只能靠 pgrep 猜 pid。
//
// Setsid 让它脱离当前终端会话：终端关了不会收到 SIGHUP，写 stdout 也不会
// 因为 tty 没了而报 EIO。
func daemonize(root string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logPath := filepath.Join(root, "logs", "scheduler.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return err
	}
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer lf.Close()

	cmd := exec.Command(exe, "schedule")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "NEWSDESK_DAEMON=1")
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// 不等它退出，但要确认它没有立刻失败（时间表不自洽、已有实例在跑、
	// 配置解析不了——这些都会在头一秒内退出）。直接返回的话用户看到
	// 「已启动」然后什么都没发生。
	time.Sleep(1200 * time.Millisecond)
	if pid, ok := readPID(root); ok && pid == cmd.Process.Pid {
		fmt.Printf("调度器已在后台启动，pid %d\n", pid)
		fmt.Printf("  日志: %s\n", logPath)
		fmt.Printf("  停止: %s\n", stopHint(pid))
		return nil
	}
	return fmt.Errorf("后台进程启动后立刻退出了，原因见 %s 末尾", logPath)
}

func pidPath(root string) string { return filepath.Join(root, "state", "scheduler.pid") }

func readPID(root string) (int, bool) {
	raw, err := os.ReadFile(pidPath(root))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// procRoot 是 /proc 的位置。测试把它指到临时目录：cmdline 与 cgroup 都从这里读，
// 这样不用真的有进程跑在 newsdesk.service 里，也能逐条核对 stop 发信号前的判断。
var procRoot = "/proc"

// pidIsOurs pid 文件里的进程还是不是本机调度器。
//
// pid 文件残留、进程被强杀后 pid 被 OS 复用给无关程序时，没有这层核对
// stop 会对一个毫不相干的进程发 SIGTERM。/proc 读不到（非 Linux）返回
// true：退回旧行为，那台机器上 pid 文件和进程同属、误杀窗口小得多。
func pidIsOurs(pid int) bool {
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return true
	}
	cmd := strings.ReplaceAll(string(raw), "\x00", " ")
	return strings.Contains(cmd, "newsdesk") && strings.Contains(cmd, "schedule")
}

// unitName 是托管调度器的 systemd 用户单元（~/.config/systemd/user/）。
const unitName = "newsdesk.service"

// restartHint 按调度器**实际的托管方式**给重启命令。
//
// 调度器由单元托管时（Restart=on-failure、日志进 journald），照
// 「newsdesk stop && newsdesk schedule -d」做一遍，新进程就脱离了单元监管：
// 单元的 Restart 管不到它，下次开机单元再拉起一个实例，两者只靠单实例锁互斥。
// status 的提示是每次都会被看到的那一句，所以按进程在不在单元里选文案，
// 而不是按机器上有没有单元文件——后者要猜，前者是事实。
func restartHint(pid int) string { return hintFor(managedByUnit(pid)) }

func hintFor(unit bool) string {
	if unit {
		return "systemctl --user restart " + unitName
	}
	return "newsdesk stop && newsdesk schedule -d"
}

// stopHint 按调度器**实际的托管方式**给停止命令，判法与 restartHint 同一处。
//
// 单元是 Restart=on-failure，而 stop 发的 SIGTERM 在 systemd 眼里是干净退出：
// 发完信号单元停在 inactive、不会再拉起，流水线停到下次开机，唯一的兜底是
// Worker 默认 26 小时后的停更告警。所以由单元托管时「停」要指 systemctl，
// 三处会被人照做的地方（stop 的拒绝、run 的拒绝、daemonize 的「停止」行）都用它。
func stopHint(pid int) string { return stopHintFor(managedByUnit(pid)) }

func stopHintFor(unit bool) string {
	if unit {
		return "systemctl --user stop " + unitName
	}
	return "newsdesk stop"
}

// managedByUnit 调度器进程是不是跑在 newsdesk.service 单元里。
//
// 读 /proc/<pid>/cgroup：用户单元的 cgroup 形如
// /user.slice/user-1000.slice/user@1000.service/app.slice/newsdesk.service。
// 不用 INVOCATION_ID 判——status 是另一个进程，拿不到调度器的环境，
// 仍得读 /proc/<pid>/environ，不如直接读 cgroup。读不到（非 Linux、进程刚退出）
// 返回 false 退回现文案，与 pidIsOurs 的约定一致。
func managedByUnit(pid int) bool {
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return false
	}
	return unitHosted(string(raw))
}

// unitHosted 从 /proc/<pid>/cgroup 的内容判断进程在不在单元里。
//
// 每行一个层级。v2 是「0::<路径>」，v1 是「<层级>:<控制器>:<路径>」，所以取
// 最后一个冒号之后的部分再比。只认路径以 /newsdesk.service 结尾：contains 的话
// 单元里跑着别的 newsdesk 进程、或路径里碰巧带这个词都会误判，而误判的后果
// 是提示一条脱离监管的命令。
func unitHosted(cgroup string) bool {
	for _, line := range strings.Split(cgroup, "\n") {
		i := strings.LastIndex(line, ":")
		if i < 0 {
			continue
		}
		p := strings.TrimSpace(line[i+1:])
		if strings.HasSuffix(p, "/"+unitName) {
			return true
		}
	}
	return false
}

// cmdStop 停掉后台调度器。
//
// 发 SIGTERM 而不是 SIGKILL：调度器要把手上的任务收干净、删掉 pid 文件。
// 正在跑模型的话那个子进程会跟着被杀，但**不会**记成任务失败——
// 重启后按「今天还没跑」正常补跑。
//
// 调度器由 systemd 用户单元托管时**不发信号**（#6）：SIGTERM 是干净退出，
// Restart=on-failure 不会拉起它，单元停在 inactive 直到下次开机——当天四档全缺，
// 26 小时后才由停更告警发现。拒绝要以非零退出码结束：调度器还在跑，
// 「newsdesk stop && …」这类脚本不能误以为已经停了。
func cmdStop(ctx context.Context, args []string) error {
	root, err := findRoot()
	if err != nil {
		return err
	}
	pid, ok := readPID(root)
	if !ok {
		fmt.Println("调度器没在运行（没有 pid 文件）")
		return nil
	}
	if !alive(pid) {
		fmt.Printf("调度器没在运行（pid %d 已不存在），清掉残留的 pid 文件\n", pid)
		return os.Remove(pidPath(root))
	}
	if !pidIsOurs(pid) {
		fmt.Printf("pid %d 还活着，但不是 newsdesk 调度器（pid 已被复用），不发信号，清掉残留的 pid 文件\n", pid)
		return os.Remove(pidPath(root))
	}
	if managedByUnit(pid) {
		return fmt.Errorf("调度器由 %s 托管（pid %d），不发信号：SIGTERM 是干净退出，"+
			"Restart=on-failure 不会拉起，流水线会停到下次开机；要停用 %s",
			unitName, pid, stopHintFor(true))
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("发送停止信号给 pid %d: %w", pid, err)
	}
	// 等它自己收尾。正在跑模型时子进程要花一两秒才退干净。
	for i := 0; i < 100; i++ {
		if !alive(pid) {
			fmt.Printf("已停止（pid %d）\n", pid)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("pid %d 收到 SIGTERM 后 10 秒仍未退出，可能卡在某个子进程上；"+
		"确认无妨后用 kill -9 %d", pid, pid)
}
