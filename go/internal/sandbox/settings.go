package sandbox

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// rulePath 把绝对路径写成权限规则认的绝对路径。
//
// ⚠️ 权限规则 Read(...) / Edit(...) 里的路径按 gitignore 的规矩解释：`/x` 是**相对设置文件
// 所在目录**的，绝对路径要写 `//x`。sandbox.filesystem 里的路径则是普通绝对路径。两边语义
// 不同，写错既不报错也不告警，规则只是什么都匹配不上。2026-10-20 用同一份设置实测：
// Read(/abs/a.txt) 照样读到、Read(//abs/b.txt) 被拒，Edit 同理。在那之前这里生成的 Read
// 拒绝全部落空：仓库外靠 blockReadsOutsideWorkingDirectories 和 seatbelt 挡着，仓库里的
// config.conf 对 Read 工具是敞开的。
func rulePath(p string) string { return "/" + filepath.Clean(p) }

// Settings 是传给 claude 的权限文件。
//
// 拒读路径从 DenyForEngine/DenyFiles 生成，和 seatbelt profile 同源——
// 两份手写清单会各自漂移：装了新的带凭据的 CLI 只改一头，另一头默默落后。
//
// danger 为 true 时走 DangerSettings：不设任何限制，见那里的说明。
func Settings(home, root string, danger bool) ([]byte, error) {
	if danger {
		return DangerSettings()
	}
	var denyRead []string
	denyRead = append(denyRead, DenyForEngine(home, root, "claude")...)
	denyRead = append(denyRead, DenyFiles(home, root)...)
	// 钥匙串只在这一层拒：它由 claude 自己在沙箱外读，模型执行的命令不该碰。
	// 放进 seatbelt 会把 codex 的登录态一起掐断。
	denyRead = append(denyRead, filepath.Join(home, "Library", "Keychains"))

	readRules := make([]string, 0, len(denyRead))
	for _, p := range denyRead {
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			readRules = append(readRules, "Read("+rulePath(p)+"/**)")
		} else {
			readRules = append(readRules, "Read("+rulePath(p)+")")
		}
	}
	all, err := ProtectedPaths(home, root)
	if err != nil {
		return nil, fmt.Errorf("列仓库根以生成拒写清单: %w", err)
	}
	protected := writeTargets(all)
	// Write/Edit 是 CLI 自己执行的，不经沙箱，sandbox.filesystem 管不到它们，只认 Edit(...)
	// 规则（2026-10-20 实测：denyWrite 里的 go/、prompts/，Write 照样写进）。default 模式下
	// 只有 allow 里的路径免审批，别处的编辑都要审批、无人值守当场拒；protected 再显式拒
	// 一遍，哪天有人把 allow 放宽了，这些地方照样写不进。
	var allow []string
	for _, p := range WritableDirs(root) {
		allow = append(allow, "Edit("+rulePath(p)+"/**)")
	}
	deny := readRules
	for _, p := range protected {
		deny = append(deny, "Edit("+rulePath(p)+")", "Edit("+rulePath(p)+"/**)")
	}
	deny = append(deny,
		"Bash(git push:*)", "Bash(gh repo:*)", "Bash(gh auth:*)", "Bash(gh secret:*)",
		"Bash(oci:*)", "Bash(ssh:*)", "Bash(scp:*)", "Bash(security:*)",
		"Bash(sudo:*)", "Bash(launchctl:*)", "Bash(crontab:*)")

	cfg := map[string]any{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"_generated": "由 internal/sandbox 生成，勿手改；" +
			"拒读路径与 seatbelt profile 同源，见 internal/sandbox/paths.go",
		"permissions": map[string]any{
			// 不用 acceptEdits：它对工作目录里的编辑一律放行，而工作目录是整个仓库。
			"defaultMode":                         "default",
			"allow":                               allow,
			"blockReadsOutsideWorkingDirectories": true,
			"disableBypassPermissionsMode":        "disable",
			"deny":                                deny,
		},
		"sandbox": map[string]any{
			"enabled": true,
			// 沙箱起不来必须整个拒绝运行，不静默降级成无防护
			"failIfUnavailable": true,
			// 为 true 时 dangerouslyDisableSandbox 参数可以绕过防护
			"allowUnsandboxedCommands": false,
			"autoAllowBashIfSandboxed": true,
			"network": map[string]any{
				// 所有联网都在采集层。分析层一旦能出网，拒读凭据就没意义了
				"allowedDomains":    []string{},
				"strictAllowlist":   true,
				"allowLocalBinding": false,
			},
			"filesystem": map[string]any{
				"denyRead":   denyRead,
				"allowWrite": WritableDirs(root),
				// 真正收口的是这一项，见 ProtectedPaths
				"denyWrite": protected,
			},
		},
		"disableAllHooks":        true,
		"autoMemoryEnabled":      false,
		"includeGitInstructions": false,
		// 这两条原本来自交互式会话的全局设置，而引擎现在不加载它
		// （--setting-sources ""），所以显式写回来：
		//   非必要流量关掉——否则每轮都会去探遥测/更新，沙箱里必然失败并留下噪声日志；
		//   动态工具加载关掉——它会让工具面随会话漂移，文件工具可能整个不出现。
		"env": map[string]any{
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "true",
			"ENABLE_TOOL_SEARCH":                       "false",
		},
	}
	return json.MarshalIndent(cfg, "", "  ")
}

// writeTargets 拒写清单里真正要交给 claude 沙箱的那些：去掉「不存在、且某个祖先已在
// 清单里」的路径。
//
// claude 把 Edit 拒绝规则与 denyWrite 一起转成沙箱的写入限制；Linux 上为了堵住「新建」，
// 它会在不存在的路径上先建一个挂载点再盖上去。父目录已经是只读挂载时挂载点建不出来，
// 整个沙箱起不来，每一条 Bash 都失败（bwrap: Can't create file …/ts/.dev.vars: Read-only
// file system）——2026-12-07 迁到 Linux 服务器第一档就是这样，模型只剩 Read/Write 硬撑。
// 只从 sandbox.filesystem 里拿掉不够（实测照样失败），Edit 规则也得一起拿掉。
//
// 不损失防护：祖先只读已经挡住在它下面新建任何东西（Edit(祖先/**) 管工具层，沙箱的只读
// 挂载管 Bash）；macOS 的 subpath 规则本来就覆盖子路径。父目录可写的（仓库根下还没建
// 出来的 go.work、.mcp.json…）照留——实测挂载点不会留在宿主机上。读限制不在这里：
// 不存在的路径 claude 直接跳过，没有这个问题。每档开跑前重新生成，文件之后建出来了
// 下一档自然会列进去。
func writeTargets(protected []string) []string {
	set := make(map[string]bool, len(protected))
	for _, p := range protected {
		set[p] = true
	}
	var out []string
	for _, p := range protected {
		if _, err := os.Lstat(p); os.IsNotExist(err) && underAny(p, set) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// underAny p 的某个祖先（不含自己）在 set 里。
func underAny(p string, set map[string]bool) bool {
	for a := filepath.Dir(p); a != filepath.Dir(a); a = filepath.Dir(a) {
		if set[a] {
			return true
		}
	}
	return false
}

// DangerSettings 是危险模式（DANGER=1）的权限文件：**不设任何限制**。
//
// 与默认那份的差别是整套防护一起拿掉：
//   - 没有沙箱：enabled=false，而且不再 failIfUnavailable。沙箱起不来也照跑。
//   - permissions 里一条 deny 都没有：凭据目录（~/.ssh、~/.oci…）、仓库内的凭据
//     文件（config.conf、ts/wrangler.toml…）、以及 git push / ssh / sudo 这类命令
//     全部放开。
//   - blockReadsOutsideWorkingDirectories 关掉，工作目录之外也能读。
//
// ⚠️ 这一层放开的正是「模型读到的文本是别人写的」时的唯一屏障：分析层读 HN 标题、
// 仓库描述、豆瓣简介，而它的产出当天就发到公开站点上。开着它跑，等于把「不受控的
// 输入 + 凭据可读 + 可以联网」三件事同时成立。留痕在调用方：调度器启动、每档开跑、
// status、status.json 都会带上标记，跑出来的那一档也会在 schedule.json 里记一笔。
//
// 文件名与正常那份分开（state/agent-settings-danger.json），好让「这一档是在什么
// 模式下跑的」在磁盘上看得出来。
func DangerSettings() ([]byte, error) {
	cfg := map[string]any{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"_generated": "由 internal/sandbox 生成（DANGER=1）：不经沙箱、可联网、" +
			"凭据拒读与命令拒绝全部关闭。默认那份见 state/agent-settings.json",
		"permissions": map[string]any{
			// 绕过一切权限检查，且不再禁掉 bypass 模式（默认那份里是 disable）
			"defaultMode":                         "bypassPermissions",
			"blockReadsOutsideWorkingDirectories": false,
		},
		"sandbox": map[string]any{
			"enabled": false,
			// 与默认那三条相反：沙箱起不来不拦、允许绕过沙箱
			"failIfUnavailable":        false,
			"allowUnsandboxedCommands": true,
			"autoAllowBashIfSandboxed": true,
		},
		// 与默认那份保持一致：这三项是会话卫生，不是这次要放开的能力
		"disableAllHooks":        true,
		"autoMemoryEnabled":      false,
		"includeGitInstructions": false,
	}
	return json.MarshalIndent(cfg, "", "  ")
}

// WriteSettings 渲染到 state/ 下并返回路径。
//
// 危险模式落到另一个文件名，正常的那些消费方（doctor 的自检、sandbox 子命令）
// 一眼就能看出当前是哪一份。
func WriteSettings(home, root string, danger bool) (string, error) {
	b, err := Settings(home, root, danger)
	if err != nil {
		return "", err
	}
	name := "agent-settings.json"
	if danger {
		name = "agent-settings-danger.json"
	}
	p := filepath.Join(root, "state", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	return p, os.WriteFile(p, b, 0o600)
}
