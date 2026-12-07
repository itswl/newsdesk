package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bwrap 拒绝在符号链接上挂载（Can't mount on symlink destination）。仓库根的
// CLAUDE.md 是指向 AGENTS.md 的软链（仓库约定），挂载目的地必须先解析成真实
// 路径，否则整个沙箱起不来——而沙箱是 fail-closed 的，起不来整档都不跑。
// 这条在 macOS 上测不出来（seatbelt 没这个限制），所以参数生成抽成了纯函数。
func TestBwrapResolvesSymlinkDestinations(t *testing.T) {
	root := t.TempDir()
	write := func(name string, dir bool) string {
		p := filepath.Join(root, name)
		var err error
		if dir {
			err = os.MkdirAll(p, 0o755)
		} else {
			err = os.WriteFile(p, []byte("x"), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	agents := write("AGENTS.md", false)
	conf := write("config.conf", false)
	godir := write("go", true)
	if err := os.Symlink(agents, filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}

	argv := strings.Join(bwrapArgs(
		[]string{filepath.Join(root, "CLAUDE.md")},
		[]string{conf},
		[]string{godir, conf}, // 同一路径也在只读清单里（ProtectedPaths 的实际形状）
	), " ")

	// 临时目录路径自身可能带软链（macOS 的 /var → /private/var），断言一律用解析后的真实路径
	resolve := func(p string) string {
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	realAgents, realConf, realGo := resolve(agents), resolve(conf), resolve(godir)

	if !strings.Contains(argv, "--tmpfs "+realAgents) {
		t.Errorf("拒写目的地应解析成软链的真实路径 %s：%s", realAgents, argv)
	}
	if strings.Contains(argv, filepath.Join(root, "CLAUDE.md")) {
		t.Errorf("argv 里不应再出现软链路径（bwrap 会拒绝挂载）：%s", argv)
	}
	if !strings.Contains(argv, "--ro-bind /dev/null "+realConf) {
		t.Errorf("存在的凭据文件应被 /dev/null 盖住：%s", argv)
	}
	if !strings.Contains(argv, "--ro-bind "+realGo+" "+realGo) {
		t.Errorf("只读目录应绑定真实路径：%s", argv)
	}
	// 挂载按顺序生效、后绑的赢：凭据文件的 /dev/null 遮蔽必须落在只读重绑
	// **之后**——ro 会重绑同路径（ProtectedPaths 列了仓库根全部条目），甚至
	// 重绑它的父目录（ts/wrangler.toml 被 ts/ 带回来），遮蔽必须最后落
	maskIdx := strings.LastIndex(argv, "--ro-bind /dev/null "+realConf)
	rebindIdx := strings.LastIndex(argv, "--ro-bind "+realConf+" "+realConf)
	if maskIdx == -1 {
		t.Fatalf("凭据文件应被 /dev/null 遮蔽：%s", argv)
	}
	if rebindIdx != -1 && rebindIdx > maskIdx {
		t.Errorf("只读重绑不能落在遮蔽之后（后绑的赢，会露出真实内容）：%s", argv)
	}
}
