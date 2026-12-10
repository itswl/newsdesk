// Package history 跨期比对：把「今天 vs 前 N 天」的差异算成确定性的量。
//
// 为什么算在采集层而不是让模型自己翻历史：模型逐日读原始数据既贵又容易看漏；
// 更重要的是「新出现 / 已报过 / 连续第几天」这类判断必须是确定性的——
// 交给模型凭印象判断，写出来的「今日增量」就不可信了。
//
// 输出的字段名是 prompts 的契约，改名等于改 prompt。
package history

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/itswl/newsdesk/internal/store"
)

// Window 回看一周。再长意义不大：话题很少真热过三四天，
// 拉到两周主要是把不更新的源的陈年条目翻出来，信号被噪声淹掉。
const Window = 7

// Cap 只带信号不带清单：全量条目在各源自己的文件里已经有了，
// 这里重复一遍既占上下文又没新信息。
//
// ai 的 repeat_items 不截：那份名单本身就是判定，见 ainews()。
const Cap = 12

var reDate = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// daysBefore 按日期倒序返回 date 之前 n 个**日历日**内的数据目录。
//
// 以前是最近 n 个目录：停跑数日后恢复时，十天前的目录也算「近 7 天」。
// 文案（prompt、报告）说的是近 7 天，就按日历算；目录比窗口老直接不算。
func daysBefore(st *store.Store, src, date string, n int) [][2]string {
	dirs, _ := filepath.Glob(filepath.Join(st.Root, "data", src, "*"))
	cutoff := ""
	if t, err := time.Parse("2006-01-02", date); err == nil {
		cutoff = t.AddDate(0, 0, -n).Format("2006-01-02")
	}
	var days []string
	for _, d := range dirs {
		b := filepath.Base(d)
		if !reDate.MatchString(b) || b >= date {
			continue
		}
		if cutoff != "" && b < cutoff {
			continue
		}
		days = append(days, b)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))
	if cutoff == "" && len(days) > n {
		days = days[:n] // date 认不出来（旧调用）：退回最近 n 个目录
	}
	out := make([][2]string, len(days))
	for i, d := range days {
		out[i] = [2]string{d, filepath.Join(st.Root, "data", src, d)}
	}
	return out
}

func loadJSON(path string, v any) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

// NormLink 链接归一化，用于判重。
//
// ⚠️ 协议头与主机名不区分大小写（HTTPS://EXAMPLE.COM/... 与小写版是同一条），
// 所以只小写这两段；整串小写会把大小写敏感的路径/查询 ID 合并成一条。
//
// ⚠️ 查询参数只剥跟踪用的那几种，不能整段剥掉。以前 `?` 之后一概不要，HN 的
// Ask/Tell/Launch 帖（`item?id=…`）、YouTube（`watch?v=…`）、WordPress（`?p=…`）
// 各自塌成同一个链接：窗内第一帖之后的每一条新帖都被判成「X 日已出现」，日期还是
// 别的帖子的。11-02 的 Mythos 泄露、11-04 的 Codex 训练开关都这样被写成了旧闻。
func NormLink(u string) string {
	s := strings.TrimSpace(u)
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	query := ""
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s, query = s[:i], s[i+1:]
	}
	// 只小写「主机」部分：整串小写会把大小写敏感的 ID 合并
	// （YouTube watch?v=AbC 与 ?v=aBc 是两条不同的视频）。
	// 协议头不区分大小写、主机名不区分大小写，所以这两段小写是安全的，
	// 路径与查询值原样保留。
	if i := strings.Index(s, "://"); i >= 0 {
		rest := s[i+3:]
		host, path := rest, ""
		if j := strings.IndexByte(rest, '/'); j >= 0 {
			host, path = rest[:j], rest[j:]
		}
		s = strings.TrimPrefix(strings.ToLower(host), "www.") + path
	} else if j := strings.IndexByte(s, '/'); j > 0 && strings.Contains(s[:j], ".") {
		s = strings.TrimPrefix(strings.ToLower(s[:j]), "www.") + s[j:]
	}
	s = strings.TrimRight(s, "/")
	var keep []string
	for _, p := range strings.Split(query, "&") {
		if p != "" && !trackingParam(p) {
			keep = append(keep, p)
		}
	}
	if len(keep) == 0 {
		return s
	}
	sort.Strings(keep) // 参数换个顺序还是同一个地址
	return s + "?" + strings.Join(keep, "&")
}

// trackingParam 只认记录来源的参数：同一篇内容从不同入口进来，这些值不一样，
// 指向的东西却不变。宁可少认：多认一个，就有一批不同的内容被归成同一条。
func trackingParam(p string) bool {
	k, _, _ := strings.Cut(p, "=")
	k = strings.ToLower(k)
	if strings.HasPrefix(k, "utm_") {
		return true
	}
	switch k {
	case "fbclid", "gclid", "dclid", "msclkid", "yclid", "igshid",
		"mc_cid", "mc_eid", "_hsenc", "_hsmi", "mkt_tok", "ref", "ref_src", "smid":
		return true
	}
	return false
}

var rePunct = regexp.MustCompile(`[【】\[\]（）()「」“”"'：:，,。.！!？?、·\-—_\s]`)

// NormTitle 标题归一化：去标点与空白后比较。
func NormTitle(t string) string { return strings.ToLower(rePunct.ReplaceAllString(t, "")) }

// Build 算一个源的跨期比对并写出 history.json。
//
// w 是这一档的任务日志；nil 时写标准输出。
func Build(st *store.Store, src, date string, w io.Writer) error {
	if w == nil {
		w = os.Stdout
	}
	dd := filepath.Join(st.Root, "data", src, date)
	if fi, err := os.Stat(dd); err != nil || !fi.IsDir() {
		return fmt.Errorf("没有 %s 的 %s 数据", src, date)
	}
	var out map[string]any
	var err error
	switch src {
	case "ainews":
		out, err = ainews(st, date, dd)
	case "momoyu":
		out, err = momoyu(st, date, dd)
	case "douban":
		out, err = douban(st, date, dd)
	case "trending":
		out, err = trending(st, date, dd)
	default:
		return fmt.Errorf("未知源: %s", src)
	}
	if err != nil {
		return err
	}
	out["_window_days"] = Window
	out["_generated"] = time.Now().Format(time.RFC3339)
	if err := store.WriteJSON(filepath.Join(dd, "history.json"), out, true); err != nil {
		return err
	}
	key := map[string]string{"ainews": "new_count", "momoyu": "new_today_count",
		"douban": "history_days", "trending": "history_boards"}[src]
	fmt.Fprintf(w, "跨期比对 -> %s/history.json（回看 %d 天，%s=%v）\n",
		st.RelTo(dd), Window, key, out[key])
	if f, ok := out["freshness"].(map[string]any); ok {
		if u, _ := f["no_new"].([]string); len(u) > 0 {
			fmt.Fprintf(w, "⚠ 一条新进都没有（条目与上一期 %s 相同）: %s\n", f["prev_day"], strings.Join(u, "、"))
		}
	}
	return nil
}
