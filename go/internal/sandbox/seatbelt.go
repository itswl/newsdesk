package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Wrapper 返回把命令包进沙箱的前缀 argv。
//
// macOS 用 seatbelt（deny file-read* → 访问返回 EPERM），
// Linux 用 bubblewrap（空 tmpfs / /dev/null 盖住敏感路径 → 看到的是空内容）。
// 两者语义略有差别（拒绝 vs 遮蔽），效果一致：凭据读不出来。
//
// **没有可用沙箱就返回错误，不降级。** 分析层要处理外部不可信文本，
// 无沙箱等于无防护。
func Wrapper(home, root, engine string) ([]string, error) {
	deny := DenyForEngine(home, root, engine)
	files := DedupPaths(append(DenyFiles(home, root), LocalExtra(root)...))
	// 与 claude 那份同一个来源：仓库里除 reports/ 与临时目录以外一律不许写
	ro, err := ProtectedPaths(home, root)
	if err != nil {
		return nil, fmt.Errorf("列仓库根以生成拒写清单: %w", err)
	}
	// 清单为空必须拒绝：下面会生成一份 (literal "") 什么都不拦的 profile，
	// 那比没有沙箱更糟，因为它看起来有。
	if len(deny) == 0 || len(ro) == 0 {
		return nil, fmt.Errorf("沙箱路径清单为空，拒绝运行")
	}

	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err != nil {
			return nil, fmt.Errorf("找不到 sandbox-exec（macOS 应自带）")
		}
		var b strings.Builder
		b.WriteString(";; 由 internal/sandbox 生成，勿手改\n(version 1)\n(allow default)\n")
		b.WriteString("(deny file-read*\n")
		for _, p := range deny {
			fmt.Fprintf(&b, "  (subpath %q)\n", p)
		}
		for _, p := range files {
			fmt.Fprintf(&b, "  (literal %q)\n", p)
		}
		b.WriteString("  )\n(deny file-write*\n")
		for _, p := range ro {
			fmt.Fprintf(&b, "  (subpath %q)\n", p)
		}
		b.WriteString("  )\n")
		prof := filepath.Join(root, "state", "sandbox.sb")
		if err := os.MkdirAll(filepath.Dir(prof), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(prof, []byte(b.String()), 0o644); err != nil {
			return nil, err
		}
		return []string{"sandbox-exec", "-f", prof}, nil

	case "linux":
		if _, err := exec.LookPath("bwrap"); err != nil {
			return nil, fmt.Errorf("找不到 bwrap（bubblewrap）。分析层要处理外部不可信" +
				"文本，没有沙箱等于无防护，拒绝运行。请先安装：apt install bubblewrap")
		}
		return append(bwrapArgs(deny, files, ro), "--"), nil

	default:
		return nil, fmt.Errorf("不支持的平台 %s：没有可用沙箱，拒绝运行", runtime.GOOS)
	}
}

// bwrapArgs 拼 bubblewrap 的挂载参数。
//
// bwrap 拒绝在符号链接上挂载（Can't mount on symlink destination）：仓库根的
// CLAUDE.md 是指向 AGENTS.md 的软链（仓库约定，两者内容一致），直接挂会整个
// 沙箱起不来。所以挂载目的地先解析成真实路径——挂住的就是软链的落点，写它
// 和写软链是同一个 inode，防护不因解析而松动。
func bwrapArgs(deny, files, ro []string) []string {
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	// --unshare-pid + 新 /proc：codex 的 Wrapper 路径上这层还顶着「看宿主
	// 进程表」：同 uid 可读 /proc/<pid>/environ，把调度器及其它进程环境里
	// 的密钥读走。独立 pid 命名空间后宿主进程不可见（本进程自己的子进程
	// 除外，Bash 子命令也照常）。
	argv := []string{"bwrap", "--dev-bind", "/", "/", "--proc", "/proc", "--unshare-pid", "--die-with-parent"}
	// 顺序有讲究：挂载按顺序生效、后绑的赢。deny 先遮蔽，ro 把被遮蔽的目录
	// （go/、prompts/）恢复成「可读不可写」，files 的 /dev/null 遮蔽**最后**落
	// ——凭据文件的遮蔽必须盖过 ro 对同路径、乃至对其父目录的重绑，否则
	// ts/wrangler.toml 会被 ts/ 的只读重绑整个带回来（实测露出真实内容）。
	// seatbelt 是 deny 优先、没有顺序问题，这套只属于 bwrap。
	for _, p := range deny {
		// 只对目录挂 tmpfs：LocalExtra 里列的文件（如 ~/.bash_history、
		// 会话库文件）被挂 tmpfs 会报「Destination is not a directory」
		// 整档沙箱起不来。文件由下面 files 段的 /dev/null 遮蔽覆盖。
		if isDir(p) {
			argv = append(argv, "--tmpfs", real(p))
		}
	}
	for _, p := range ro {
		if exists(p) {
			rp := real(p)
			argv = append(argv, "--ro-bind", rp, rp)
		}
	}
	for _, p := range files {
		if exists(p) {
			argv = append(argv, "--ro-bind", "/dev/null", real(p))
		}
	}
	return argv
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
