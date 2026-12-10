// Package leak 在发布前扫产出里有没有混进凭据。
//
// 为什么需要这一道：分析层是唯一接触外部不可信文本的环节（RSS 正文、仓库描述、
// 热榜标题），而它的产出会**公开发布**。沙箱禁网，令牌拿不出去，但「写进报告」
// 这条路径禁网拦不住——报告第二天就在公开站点上了。
//
// 这一层不依赖任何引擎内部行为，确定有效。
package leak

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Hit 只记位置和类型，不记内容——把凭据打进日志就自相矛盾了。
type Hit struct {
	File string
	Line int
	What string
}

// shapes 不依赖配置、按形状认的常见凭据。
// 配置里没写全、或模型从别处抄来的也能拦下。
var shapes = []struct {
	name string
	re   *regexp.Regexp
}{
	{"Anthropic key", regexp.MustCompile(`sk-ant-[A-Za-z0-9_\-]{20,}`)},
	{"OpenAI 风格 key", regexp.MustCompile(`\bsk-[A-Za-z0-9]{32,}\b`)},
	{"GitHub token", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`)},
	{"Cloudflare token", regexp.MustCompile(`\bcf(?:ut|at|k)_[A-Za-z0-9_\-]{20,}\b`)},
	{"AWS key id", regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	// 这条有意不加 ^ 锚点：检测要的是「行里任何位置出现」——令牌可以嵌在报告句子、
	// markdown 链接中间，加了锚会漏检。CodeQL 的 missing-regexp-anchor 针对的是
	// 「拿正则清洗/校验 URL」的场景（不锚定会被前缀绕过），这里是反过来找命中，
	// 超集匹配正是安全方向（宁可误报拦下发布，不可漏放）。
	// 该告警已按 false positive 在安全页 dismiss（CodeQL 无内联抑制机制）。
	{"Slack/飞书 webhook", regexp.MustCompile(`https://(?:hooks\.slack\.com|open\.(?:feishu|larksuite)\.com)/\S{20,}`)},
	{"私钥块", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
}

// 只扫文本产出。图片之类里的字节序列碰巧命中没有意义。
// 扫的是「会公开发布、且内容来自模型或配置」的那几类文本。图标那种二进制不在此列；
// .webmanifest 是站点产出的一部分（webapp 清单），跟 .json 一样按文本扫。
var scanExt = map[string]bool{".md": true, ".html": true, ".xml": true, ".json": true,
	".txt": true, ".webmanifest": true}

// Scan 扫若干目录。secrets 是配置里的真实值（太短的不要——空值或 none 会命中一切）。
//
// 失败关闭：任何文件打不开、读不完、或产出里出现符号链接，都以错误返回，
// 调用方必须据此拒绝发布。以前这些错误一律静默跳过——等于「没扫」也算通过，
// 而自检存在的唯一意义就是拦下漏网的凭据。
func Scan(dirs []string, secrets map[string]string) ([]Hit, error) {
	var hits []Hit
	var firstErr error
	note := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	for _, base := range dirs {
		err := filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				note(fmt.Errorf("走访 %s: %w", p, err))
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				// 产出目录里不该有符号链接：它能指向仓库外任意文件，自检扫的
				// 是链接本身（空内容）、发布同步跟的却是目标——被链接顶替的
				// 报告正是最典型的绕过。直接判失败，不跟随解析。
				note(fmt.Errorf("产出里有符号链接 %s，不扫描链接目标，拒绝发布", p))
				return nil
			}
			if d.IsDir() || !scanExt[strings.ToLower(filepath.Ext(p))] {
				return nil
			}
			f, err := os.Open(p)
			if err != nil {
				note(fmt.Errorf("打不开 %s: %w", p, err))
				return nil
			}
			defer f.Close()
			// 不用 bufio.Scanner：它有行长上限（以前的 4MiB 上限到顶后整段
			// 剩余内容都不扫了，而且从不查 Err）。Reader 逐行读任意长，
			// 超长行再分窗扫（窗口重叠量足够盖住任何凭据的长度）。
			br := bufio.NewReaderSize(f, 64*1024)
			for n := 1; ; n++ {
				line, rerr := br.ReadString('\n')
				if line != "" {
					scanLine(&hits, p, n, strings.TrimRight(line, "\r\n"), secrets)
				}
				if rerr != nil {
					if rerr != io.EOF {
						note(fmt.Errorf("读 %s: %w", p, rerr))
					}
					break
				}
			}
			return nil
		})
		if err != nil {
			note(fmt.Errorf("走访 %s: %w", base, err))
		}
	}
	return hits, firstErr
}

const longLine = 1 << 20

// scanLine 对一物理行做两遍：原文与「打散后拼接」变体。模型把凭据用零宽字符
// 或 markdown 强调符打断时，渲染出来仍是可读文本，原文匹配必然落空——第二遍
// 去掉零宽与强调符再比，命中口径不变（仍只是已知的长凭据与形状）。
func scanLine(hits *[]Hit, path string, n int, line string, secrets map[string]string) {
	if len(line) > longLine {
		const win, overlap = 512 << 10, 4096
		for off := 0; off < len(line); off += win - overlap {
			end := min(len(line), off+win)
			scanText(hits, path, n, line[off:end], secrets)
			if end == len(line) {
				break
			}
		}
		return
	}
	scanText(hits, path, n, line, secrets)
	if sq := squash(line); sq != line {
		scanText(hits, path, n, sq, secrets)
	}
}

func scanText(hits *[]Hit, path string, n int, text string, secrets map[string]string) {
	for k, v := range secrets {
		if len(v) >= 12 && strings.Contains(text, v) {
			*hits = append(*hits, Hit{path, n, "config 里的 " + k})
		}
	}
	for _, s := range shapes {
		if s.re.MatchString(text) {
			*hits = append(*hits, Hit{path, n, s.name})
		}
	}
}

var zeroWidth = strings.NewReplacer("\u200b", "", "\u200c", "", "\u200d", "", "\ufeff", "")

func squash(line string) string {
	s := zeroWidth.Replace(line)
	// markdown 强调/围栏符：去掉后文本不变、渲染结果不变，只影响字面匹配。
	s = strings.NewReplacer("*", "", "`", "", "~", "").Replace(s)
	return s
}

// Report 打印并返回是否有命中。w 是这一档的任务日志；nil 时写标准输出。
//
// 以前直接 fmt.Println：守护进程下只落在 scheduler.log，单档日志里看不出这一档做没做过
// 自检，拒绝发布时也看不到是哪个文件哪一行。
func Report(w io.Writer, root string, hits []Hit) bool {
	if w == nil {
		w = os.Stdout
	}
	if len(hits) == 0 {
		fmt.Fprintln(w, "  ✓ 产出中未发现凭据")
		return false
	}
	fmt.Fprintln(w, "!! 产出里混进了凭据，拒绝发布：")
	for _, h := range hits {
		rel, err := filepath.Rel(root, h.File)
		if err != nil {
			rel = h.File
		}
		fmt.Fprintf(w, "   %s:%d  %s\n", rel, h.Line, h.What)
	}
	fmt.Fprintln(w, "!! 先把这些内容从报告里删掉，确认凭据是否需要轮换，再重新发布。")
	return true
}
