package fetch

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/itswl/newsdesk/internal/store"
)

type Feed struct {
	Name, URL, Tier string
	Cap             int           // 每源上限，0 = 用默认
	Pause           time.Duration // 抓取前等待，应对限流
}

// 分层不是装饰：报告里「厂商公告」和「社区讨论」的权重不同，
// 分类随时间会调整，但一手/二手/社区这三档是稳定的。
//
// 每源上限：论文和社区帖天天都有，不限的话会把厂商公告、深度报道淹掉——
// 实测不设限时社区源占七成、一手公告只有 2 条，日报不该是这个配比。
//
// arXiv 官方要求请求间隔 3 秒。
//
// 这里曾有 r/LocalLLaMA（社区·开源模型，cap 10）：2026-11-18 起连续 32 天抓取失败，
// Reddit 对未登录请求一律 404 拦截页 / 403 / 429，换 UA、换路径都无效（Mac 与服务器
// 两台机器都失败，不是迁移引起的），2026-12-19 决定下线（issue #2）。要补同类源得走
// Reddit OAuth 或换一个普通 HTTP 拿得到的社区源，那是另一次决定。
var Feeds = []Feed{
	{"OpenAI", "https://openai.com/news/rss.xml", "一手·厂商公告", 0, 0},
	{"Google DeepMind", "https://deepmind.google/blog/rss.xml", "一手·厂商公告", 0, 0},
	{"TechCrunch AI", "https://techcrunch.com/category/artificial-intelligence/feed/", "二手·科技媒体", 0, 0},
	{"The Verge AI", "https://www.theverge.com/rss/ai-artificial-intelligence/index.xml", "二手·科技媒体", 0, 0},
	{"Ars Technica", "https://feeds.arstechnica.com/arstechnica/technology-lab", "二手·科技媒体", 0, 0},
	{"Simon Willison", "https://simonwillison.net/atom/everything/", "二手·独立评论", 0, 0},
	{"Hacker News", "https://news.ycombinator.com/rss", "社区·首页", 12, 0},
	{"Hugging Face", "https://huggingface.co/blog/feed.xml", "一手·厂商公告", 0, 0},
	{"MIT Tech Review", "https://www.technologyreview.com/topic/artificial-intelligence/feed", "二手·科技媒体", 0, 0},
	{"Import AI", "https://importai.substack.com/feed", "二手·独立评论", 0, 0},
	{"arXiv cs.AI", "https://export.arxiv.org/api/query?search_query=cat:cs.AI" +
		"&sortBy=submittedDate&sortOrder=descending&max_results=12", "一手·论文预印本", 12, 3 * time.Second},
}

type Item struct {
	Source  string `json:"source"`
	Tier    string `json:"source_kind"`
	Title   string `json:"title"`
	Link    string `json:"link"`
	Date    string `json:"date"`
	Summary string `json:"summary,omitempty"`
	Points  int    `json:"points,omitempty"`
	Comment int    `json:"comments,omitempty"`
}

type AIDoc struct {
	FetchedAt   string `json:"fetched_at"`
	WindowHours int    `json:"window_hours"`
	Items       []Item `json:"items"`
	// sources 是 [名称, 状态, 总数, 窗内数] 的四元组数组。
	// history 要按这个形状读它来找「近期有失败的源」，所以形状不能随便改。
	Sources []aiStat `json:"sources"`
}

type aiStat struct {
	Source, Status string
	Total, Kept    int
}

// MarshalJSON 输出成四元组数组而不是对象——history 按位置读。
func (s aiStat) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{s.Source, s.Status, s.Total, s.Kept})
}

func (s *aiStat) UnmarshalJSON(b []byte) error {
	var raw []any
	if err := json.Unmarshal(b, &raw); err != nil || len(raw) < 4 {
		return err
	}
	s.Source, _ = raw[0].(string)
	s.Status, _ = raw[1].(string)
	if f, ok := raw[2].(float64); ok {
		s.Total = int(f)
	}
	if f, ok := raw[3].(float64); ok {
		s.Kept = int(f)
	}
	return nil
}

type AIOpts struct {
	Hours   int // 只保留这个时间窗内的条目
	PerFeed int // 无 Cap 的源用这个上限
}

// AINews 抓 14 个源。
//
// 所有联网都在这里——分析层跑在沙箱里，读不到凭据也出不了网。这是双引擎可互换
// 的前提：没有联网能力的引擎会用 shell 去本地翻文件硬凑答案。
func AINews(ctx context.Context, c *Client, st *store.Store, date string, o AIOpts) error {
	if o.Hours == 0 {
		o.Hours = 36
	}
	if o.PerFeed == 0 {
		o.PerFeed = 25
	}
	dd := st.Data("ainews", date)
	if err := st.MkdirAll(dd); err != nil {
		return err
	}
	cutoff := time.Now().Add(-time.Duration(o.Hours) * time.Hour)

	doc := AIDoc{FetchedAt: time.Now().Format(time.RFC3339), WindowHours: o.Hours}
	// parsedAny：至少一个源真解析出了条目（窗口外也算）。全灭时在末尾报错——
	// 以前空文档直接当成功，断网全挂会发一期空简报还不进重试。
	parsedAny := false

	// Anthropic 没有 RSS，单独解析页面
	if items, err := anthropicNews(ctx, c); err != nil {
		doc.Sources = append(doc.Sources, aiStat{"Anthropic", "FAIL", 0, 0})
		fmt.Fprintf(c.w(), "  %-18s 抓取失败: %v\n", "Anthropic", err)
	} else {
		parsedAny = parsedAny || len(items) > 0
		kept := keepFresh(items, cutoff, 0)
		doc.Items = append(doc.Items, kept...)
		doc.Sources = append(doc.Sources, aiStat{"Anthropic", "OK", len(items), len(kept)})
		fmt.Fprintf(c.w(), "  %-18s 总 %-4d 窗内 %d\n", "Anthropic", len(items), len(kept))
	}

	// Qwen 没有可用的 RSS，走 Hugging Face 的组织接口（见 qwenModels）
	if items, err := qwenModels(ctx, c); err != nil {
		doc.Sources = append(doc.Sources, aiStat{"Qwen", "FAIL", 0, 0})
		fmt.Fprintf(c.w(), "  %-18s 抓取失败: %v\n", "Qwen", err)
	} else {
		parsedAny = parsedAny || len(items) > 0
		kept := keepFresh(items, cutoff, 0)
		doc.Items = append(doc.Items, kept...)
		doc.Sources = append(doc.Sources, aiStat{"Qwen", "OK", len(items), len(kept)})
		fmt.Fprintf(c.w(), "  %-18s 总 %-4d 窗内 %d\n", "Qwen", len(items), len(kept))
	}

	for _, f := range Feeds {
		if f.Pause > 0 {
			sleep(ctx, f.Pause)
		}
		body, err := c.Get(ctx, f.URL, nil)
		if err != nil {
			doc.Sources = append(doc.Sources, aiStat{f.Name, "FAIL", 0, 0})
			fmt.Fprintf(c.w(), "  %-18s 抓取失败: %v\n", f.Name, err)
			continue
		}
		recs, err := parseFeed(body)
		if err != nil {
			// 200 的 HTML 空壳/改版结构也算失败：以前解析 0 条记 OK，
			// 静默变成「安静源」，没人发现是抓坏了。
			doc.Sources = append(doc.Sources, aiStat{f.Name, "FAIL", 0, 0})
			fmt.Fprintf(c.w(), "  %-18s 解析失败: %v\n", f.Name, err)
			continue
		}
		parsedAny = parsedAny || len(recs) > 0
		limit := f.Cap
		if limit == 0 {
			limit = o.PerFeed
		}
		if len(recs) > limit {
			recs = recs[:limit]
		}
		for i := range recs {
			recs[i].Source, recs[i].Tier = f.Name, f.Tier
		}
		kept := keepFresh(recs, cutoff, 0)
		doc.Items = append(doc.Items, kept...)
		doc.Sources = append(doc.Sources, aiStat{f.Name, "OK", len(recs), len(kept)})
		fmt.Fprintf(c.w(), "  %-18s 总 %-4d 窗内 %d\n", f.Name, len(recs), len(kept))
	}

	// HN Algolia：按分数排序的近期高热帖，与 HN 首页互补
	if n, err := hnAlgolia(ctx, c, &doc, o.Hours); err != nil {
		doc.Sources = append(doc.Sources, aiStat{"HN Algolia", "FAIL", 0, 0})
		fmt.Fprintf(c.w(), "  HN Algolia 失败: %v\n", err)
	} else {
		parsedAny = parsedAny || n > 0
		doc.Sources = append(doc.Sources, aiStat{"HN Algolia", "OK", n, n})
		fmt.Fprintf(c.w(), "  %-18s AI 相关 %d\n", "HN Algolia", n)
	}

	if err := store.WriteJSON(filepath.Join(dd, "items.json"), doc, true); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dd, "digest.txt"),
		[]byte(AIDigest(doc, nil)), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(c.w(), "-> %s/{items.json, digest.txt}  共 %d 条\n", st.RelTo(dd), len(doc.Items))
	if !parsedAny {
		// 全部源失败或解析为空：空简报不能当成功。不拦在这里的话下游会说
		// 「本期无新公告」、调度器不重试——和真安静的那天长得一模一样。
		return fmt.Errorf("全部 %d 个源都没有解析出任何条目（抓取失败或页面/feed 已改版），拒绝按空简报成功落盘", len(doc.Sources))
	}
	return nil
}

func keepFresh(items []Item, cutoff time.Time, _ int) []Item {
	var out []Item
	for _, it := range items {
		iso, t, ok := normDate(it.Date)
		it.Date = iso
		// 解析不出日期的一律保留，交给模型判断——宁可多给不可漏
		if !ok || !t.Before(cutoff) {
			out = append(out, it)
		}
	}
	return out
}

var (
	reTag = regexp.MustCompile(`<[^>]+>`)
	reWS  = regexp.MustCompile(`\s+`)
	// 站内链接，不管属性顺序：2026-10-21 改版后 class 排在了 href 前面。不收 // 开头的
	// 协议相对地址，那是别的域名。
	reAnchor   = regexp.MustCompile(`(?s)<a\b[^>]*?\shref="(/[^/"#?][^"#?]*)"[^>]*>(.*?)</a>`)
	reArticle  = regexp.MustCompile(`(?s)<article\b[^>]*>(.*?)</article>`)
	reListItem = regexp.MustCompile(`(?s)<li\b[^>]*>(.*?)</li>`)
	reTime     = regexp.MustCompile(`<time[^>]*>([^<]+)</time>`)
	reTitleCls = regexp.MustCompile(`(?s)<[a-z0-9]+[^>]*class="[^"]*title[^"]*"[^>]*>(.*?)</[a-z0-9]+>`)
	reHeading  = regexp.MustCompile(`(?s)<h[1-6][^>]*>(.*?)</h[1-6]>`)
	rePara     = regexp.MustCompile(`(?s)<p[^>]*>(.*?)</p>`)
)

func plain(s string) string {
	return strings.TrimSpace(reWS.ReplaceAllString(html.UnescapeString(reTag.ReplaceAllString(s, "")), " "))
}

// anthropicNews Anthropic 官网没有 RSS（/rss.xml、/feed.xml 都 404），只能解析页面。
func anthropicNews(ctx context.Context, c *Client) ([]Item, error) {
	body, err := c.Get(ctx, "https://www.anthropic.com/news", nil)
	if err != nil {
		return nil, err
	}
	return parseAnthropicNews(string(body))
}

// parseAnthropicNews 解析新闻列表页，按卡片切。
//
// 2026-10-21 改版后页面有两块：上面的精选卡片各是一个 <article>，日期在卡片头部、排在
// 链接前面；下面的表格每行一个 <li>，日期在同一行的日期单元格里、排在链接后面。日期都
// 不在链接里面了，旧解析器又只认 href 打头的 <a>，那天一条都没解析出来。另外新模型发布
// 那几张卡片的链接直接指向产品页、不在 /news/ 下面，只按 /news/ 找的话，最要紧的那几条
// 本来就会漏。
//
// 卡片里第一个带标题的站内链接就是这一条，第一个 <time> 是它的日期，指向同一地址的链接
// 里的段落是摘要（精选卡片头部也有段落，那是栏目名，不能拿）。没有日期的卡片跳过：导航、
// 页脚里的列表项也是 <li>。卡片切不出来再退回按链接找，改版前标题、日期、摘要都在同一个
// <a> 里面。
//
// 解析出 0 条、或者一条都没有日期，都当失败上报，不能静默返回：0 条的话这个源会无声地
// 消失，它混在 14 个源里没人会注意到少了一个；没有日期的条目 keepFresh 一律保留，页面上
// 二十几条旧闻就会天天被当成窗内新闻交给模型。
func parseAnthropicNews(body string) ([]Item, error) {
	out, partial := anthropicCards(body)
	if partial && len(out) > 0 {
		// 带日期的卡片大多没解析出条目：八成是结构小改了一部分，按成功落盘
		// 会静默只剩子集。0 条当失败之外，部分缺条同样当失败上报。
		return nil, fmt.Errorf("只解析出 %d 条、疑似页面部分改版（带日期卡片大多没配上标题链接）", len(out))
	}
	if len(out) == 0 {
		out = anthropicAnchors(body)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("解析出 0 条，页面结构可能已变")
	}
	for _, it := range out {
		if it.Date != "" {
			return out, nil
		}
	}
	return nil, fmt.Errorf("解析出 %d 条但没有一条带日期，页面结构可能已变", len(out))
}

func anthropicItem(href, title string) Item {
	return Item{Source: "Anthropic", Tier: "一手·厂商公告", Title: title, Link: "https://www.anthropic.com" + href}
}

// titleOf 链接里的标题：class 带 title 字样的元素，或者 h1–h6。没有就不是一条新闻的链接
// （栏目名、导航、页脚都是这种）。
func titleOf(inner string) string {
	h := reTitleCls.FindStringSubmatch(inner)
	if h == nil {
		h = reHeading.FindStringSubmatch(inner)
	}
	if h == nil {
		return ""
	}
	return plain(h[1])
}

// anthropicCards 返回条目与「是否疑似部分缺条」：带 <time> 的卡片不少、
// 配上标题链接的却不到一半，就是结构小改了一部分的形状。
func anthropicCards(body string) ([]Item, bool) {
	type card struct {
		at   int
		html string
	}
	var cards []card
	// RE2 没有反向引用，两种卡片分开切，再按在页面上的位置排回去
	for _, re := range []*regexp.Regexp{reArticle, reListItem} {
		for _, m := range re.FindAllStringSubmatchIndex(body, -1) {
			cards = append(cards, card{m[0], body[m[2]:m[3]]})
		}
	}
	sort.Slice(cards, func(i, j int) bool { return cards[i].at < cards[j].at })

	seen := map[string]bool{}
	var out []Item
	timedCards, yieldedCards := 0, 0
	for _, cd := range cards {
		t := reTime.FindStringSubmatch(cd.html)
		if t == nil {
			continue
		}
		timedCards++
		anchors := reAnchor.FindAllStringSubmatch(cd.html, -1)
		for _, a := range anchors {
			title := titleOf(a[2])
			if title == "" {
				continue
			}
			it := anthropicItem(a[1], title)
			if seen[it.Link] { // 精选卡片与表格会列同一条
				break
			}
			seen[it.Link] = true
			it.Date = strings.TrimSpace(t[1])
			for _, b := range anchors {
				if b[1] != a[1] {
					continue
				}
				if p := rePara.FindStringSubmatch(b[2]); p != nil && plain(p[1]) != "" {
					it.Summary = truncate(plain(p[1]), 400)
					break
				}
			}
			out = append(out, it)
			yieldedCards++
			break
		}
	}
	partial := timedCards >= 4 && yieldedCards*2 < timedCards
	return out, partial
}

// anthropicAnchors 改版前的布局：标题、日期、摘要都在同一个 /news/ 链接里面。
func anthropicAnchors(body string) []Item {
	seen := map[string]bool{}
	var out []Item
	for _, m := range reAnchor.FindAllStringSubmatch(body, -1) {
		href, inner := m[1], m[2]
		if !strings.HasPrefix(href, "/news/") {
			continue
		}
		title := titleOf(inner)
		if title == "" {
			continue
		}
		it := anthropicItem(href, title)
		if seen[it.Link] { // 同一条目在页面上可能出现多次
			continue
		}
		seen[it.Link] = true
		if t := reTime.FindStringSubmatch(inner); t != nil {
			it.Date = strings.TrimSpace(t[1])
		}
		if p := rePara.FindStringSubmatch(inner); p != nil {
			it.Summary = truncate(plain(p[1]), 400)
		}
		out = append(out, it)
	}
	return out
}

// qwenModels Qwen 的公告源。
//
// 官方博客 qwen.ai 是纯客户端渲染：普通 HTTP 只拿得到 SPA 外壳，六个常见路径都
// 没有 RSS。旧的 qwenlm.github.io feed 停在 2025-09——它在配置里躺了一年，天天
// 「OK 窗内 0」没人发现（这也是 sources_quiet 要跟 sources_failed 分开的原因）。
// 改用 Hugging Face 的组织接口：JSON、普通 HTTP，而对 Qwen 来说模型上 HF 就是
// 公告本身，博客反而滞后。
//
// 按 createdAt 排，不用 lastModified：后者 README 改一个字就刷新，2025 年的旧模型
// 会天天冒出来。
func qwenModels(ctx context.Context, c *Client) ([]Item, error) {
	body, err := c.Get(ctx, "https://huggingface.co/api/models?author=Qwen&sort=createdAt&direction=-1&limit=12",
		map[string]string{"accept": "application/json"})
	if err != nil {
		return nil, err
	}
	return parseHFModels(body)
}

func parseHFModels(body []byte) ([]Item, error) {
	var raw []struct {
		ID        string `json:"id"`
		CreatedAt string `json:"createdAt"`
		Private   bool   `json:"private"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("解析 HF 模型列表: %w", err)
	}
	var out []Item
	for _, m := range raw {
		if m.Private || m.ID == "" {
			continue
		}
		out = append(out, Item{Source: "Qwen", Tier: "一手·厂商公告", Title: m.ID,
			Link: "https://huggingface.co/" + m.ID, Date: m.CreatedAt,
			Summary: "Hugging Face 上新建的模型仓库（Qwen 的发布以模型上架为准，博客滞后）"})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("解析出 0 个模型，接口形状可能已变")
	}
	return out, nil
}

// parseFeed RSS 2.0 与 Atom 通吃。namespace 各家不同，一律按 localname 匹配。
//
// 返回 error 的情形（调用方记 FAIL、不能记 OK）：XML 读不下去、解析出 0 条。
// Atom 的 <link> 按 rel 挑：self 在前时第一个 href 是 feed 本身，拿来当条目
// 链接会让判重/出处全错。摘要累加所有文本节点（内联标签的文本也要），
// 字段只在它自己的结束标签处清——任意子元素结束就清会吃掉后半截。
func parseFeed(body []byte) ([]Item, error) {
	dec := xml.NewDecoder(strings.NewReader(string(body)))
	dec.Strict = false
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	var out []Item
	var cur *Item
	var field string
	linkFromHref := false
	for {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("feed XML 解析中断: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "item", "entry":
				cur = &Item{}
				linkFromHref = false
			case "link":
				if cur != nil {
					rel, href := "", ""
					for _, a := range t.Attr {
						if a.Name.Local == "rel" {
							rel = a.Value
						}
						if a.Name.Local == "href" {
							href = a.Value
						}
					}
					if href != "" && (rel == "" || rel == "alternate") && !linkFromHref {
						cur.Link = strings.TrimSpace(href)
						linkFromHref = true
					}
				}
			}
			field = t.Name.Local
		case xml.CharData:
			if cur == nil {
				continue
			}
			s := string(t)
			switch field {
			case "title":
				cur.Title += s
			case "link":
				if !linkFromHref {
					cur.Link += strings.TrimSpace(s)
				}
			case "pubDate", "published", "updated":
				if cur.Date == "" {
					cur.Date = strings.TrimSpace(s)
				}
			case "description", "summary", "content":
				cur.Summary += s
			}
		case xml.EndElement:
			if t.Name.Local == "item" || t.Name.Local == "entry" {
				if cur != nil && strings.TrimSpace(cur.Title) != "" {
					cur.Title = plain(cur.Title)
					cur.Summary = truncate(plain(cur.Summary), 400)
					out = append(out, *cur)
				}
				cur = nil
				linkFromHref = false
			}
			if t.Name.Local == field {
				field = ""
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("feed 里解析出 0 条（可能改版，或返回的不是 feed）")
	}
	return out, nil
}

var dateLayouts = []string{
	time.RFC1123Z, time.RFC1123, time.RFC3339, time.RFC3339Nano,
	time.RFC822, time.RFC822Z, time.RFC850,
	"2006-01-02T15:04:05Z", "2006-01-02T15:04:05-0700", "2006-01-02 15:04:05 -0700",
	"Jan 2, 2006", "2006-01-02", "Mon Jan _2 15:04:05 2006",
}

// normDate 各家日期格式不统一，统一成 ISO；解析不了返回原串并告知失败。
func normDate(s string) (string, time.Time, bool) {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "GMT", "+0000"), " UTC", " +0000"))
	if s == "" {
		return "", time.Time{}, false
	}
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.Local().Format("2006-01-02T15:04-07:00"), t, true
		}
	}
	return s, time.Time{}, false
}

type hnHit struct {
	Title     string `json:"title"`
	URL       string `json:"url"`
	Points    int    `json:"points"`
	Comments  int    `json:"num_comments"`
	CreatedAt string `json:"created_at"`
	ObjectID  string `json:"objectID"`
}

var aiKW = regexp.MustCompile(`(?i)\b(ai|llm|gpt|claude|gemini|openai|anthropic|deepmind|deepseek|qwen|llama|mistral|nvidia|gpu|tpu|agent|agentic|transformer|diffusion|model|inference|training|rag|embedding|multimodal|reasoning|copilot|cursor|xai|grok)\b`)

func hnAlgolia(ctx context.Context, c *Client, doc *AIDoc, hours int) (int, error) {
	since := time.Now().Add(-time.Duration(hours) * time.Hour).Unix()
	// numericFilters 里的 > 必须 URL 编码成 %3E，否则 Algolia 直接 400。
	// 门槛 40 分是为了滤掉噪声——低分帖在 36 小时窗里能有几百条。
	u := fmt.Sprintf("https://hn.algolia.com/api/v1/search_by_date?tags=story"+
		"&numericFilters=created_at_i%%3E%d,points%%3E40&hitsPerPage=80", since)
	body, err := c.Get(ctx, u, nil)
	if err != nil {
		return 0, err
	}
	var r struct {
		Hits []hnHit `json:"hits"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return 0, err
	}
	n := 0
	for _, h := range r.Hits {
		if !aiKW.MatchString(h.Title) {
			continue
		}
		link := h.URL
		if link == "" {
			link = "https://news.ycombinator.com/item?id=" + h.ObjectID
		}
		iso, _, _ := normDate(h.CreatedAt)
		doc.Items = append(doc.Items, Item{
			Source: "HN Algolia", Tier: "社区·高热", Title: h.Title, Link: link,
			Date: iso, Points: h.Points, Comment: h.Comments,
		})
		n++
	}
	return n, nil
}

// LoadAIDoc 读某天的 items.json。
func LoadAIDoc(path string) (AIDoc, error) {
	var doc AIDoc
	raw, err := os.ReadFile(path)
	if err != nil {
		return doc, err
	}
	return doc, json.Unmarshal(raw, &doc)
}

// AIOrder 是 digest 里条目的顺序：按源分组，源按 srcRank 排，源内保持抓取顺序。
//
// 〔编号〕就是条目在这个顺序里的位置（从 1 起）。digest 与报告排版（internal/brief）
// 都按它编号，所以顺序只在这里定义。
func AIOrder(doc AIDoc) []Item {
	bySrc := map[string][]Item{}
	var order []string
	for _, it := range doc.Items {
		if _, ok := bySrc[it.Source]; !ok {
			order = append(order, it.Source)
		}
		bySrc[it.Source] = append(bySrc[it.Source], it)
	}
	sort.SliceStable(order, func(i, j int) bool { return srcRank(order[i]) < srcRank(order[j]) })
	out := make([]Item, 0, len(doc.Items))
	for _, src := range order {
		out = append(out, bySrc[src]...)
	}
	return out
}

// AITier 源的分层。窗内一条都没有的源也要知道它是不是一手厂商源（口径里要说
// 「本期无官方新公告」），所以不能只从条目上读。
func AITier(source string) string {
	for _, f := range Feeds {
		if f.Name == source {
			return f.Tier
		}
	}
	switch source {
	case "Anthropic", "Qwen":
		return "一手·厂商公告"
	case "HN Algolia":
		return "社区·高热"
	}
	return ""
}

// AIDigest 给模型读的纯文本摘要。按源分组，源的顺序固定，便于模型对照分层。
//
// 每条带〔编号〕；tag 非 nil 时，条目后面跟上它给的【标签】（新旧判定，见
// internal/brief）。采集时还没有跨期数据，先写一份不带标签的。
func AIDigest(doc AIDoc, tag func(id int) string) string {
	var b strings.Builder
	at := time.Now()
	if t, err := time.Parse(time.RFC3339, doc.FetchedAt); err == nil {
		at = t
	}
	fmt.Fprintf(&b, "AI 新闻采集 · %s\n", at.Format("2006-01-02 15:04 -0700"))
	b.WriteString(strings.Repeat("=", 70) + "\n")
	for _, s := range doc.Sources {
		fmt.Fprintf(&b, "  %-18s %-5s 总 %-4d 窗内 %d\n", s.Source, s.Status, s.Total, s.Kept)
	}
	b.WriteString("\n〔编号〕供正文引用；【标签】是程序按条目日期和近 7 天抓取记录判定的新旧。\n")
	items := AIOrder(doc)
	for i, it := range items {
		if i == 0 || it.Source != items[i-1].Source {
			n := 0
			for _, x := range items[i:] {
				if x.Source != it.Source {
					break
				}
				n++
			}
			fmt.Fprintf(&b, "\n## %s (%s) — %d 条\n", it.Source, it.Tier, n)
		}
		extra := ""
		if it.Points > 0 {
			extra = fmt.Sprintf("  [%d分/%d评]", it.Points, it.Comment)
		}
		label := ""
		if tag != nil {
			if t := tag(i + 1); t != "" {
				label = "  【" + t + "】"
			}
		}
		fmt.Fprintf(&b, "〔%d〕%s%s%s\n    %s  %s\n", i+1, it.Title, extra, label, it.Date, it.Link)
		if it.Summary != "" {
			fmt.Fprintf(&b, "    %s\n", truncate(it.Summary, 300))
		}
	}
	return b.String()
}

func srcRank(name string) int {
	for i, f := range Feeds {
		if f.Name == name {
			return i + 1
		}
	}
	if name == "Anthropic" {
		return 0
	}
	return 99
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

var _ = url.QueryEscape
