// Package task 定义四个任务：时刻、报告文件名、文案 key。
//
// 这里是唯一事实来源：这三样散落多处的话，改时间表要同时改几处，
// 还容易漏改。
package task

import (
	"fmt"
	"os"
	"sort"
	"time"
	_ "time/tzdata" // 时区库编进二进制，不依赖机器装没装 tzdata
)

// Zone 时间表的时刻按这个时区解释——还有一切按「今天」算的东西：日期目录、
// 补跑截止点、页面上的「计划 16:40」、日志时刻。**与机器时区无关。**
//
// 2026-12-07 流水线从北京的 Mac 迁到美国 Phoenix 的服务器，机器钟改成了当地时间。
// 第一版跟着机器钟把时间表换算成 Phoenix 时刻：执行时刻对了，日期却跟着机器走——
// ai（Phoenix 15:30 = 北京次日 06:30）与 douban 落进前一天的日期目录，迁移当天那两份
// 会被同名覆盖，往后页面日期比北京晚一天，tab 上还写着「计划 01:40」。读者在北京、
// 各源按北京日翻新，所以程序自己的钟钉在北京，机器在哪个时区都不影响。
const Zone = "Asia/Shanghai"

// UseZone 进程启动时调用：把 time.Local 与子进程的 TZ 都设成 Zone。
//
// 子进程也要设：模型在沙箱里跑 date 看到的「今天」得和报告日期一致。
// 加载失败就让调用方拒绝启动——时区错了所有档会整体平移，而且看起来一切正常。
func UseZone() error {
	loc, err := time.LoadLocation(Zone)
	if err != nil {
		return fmt.Errorf("加载时区 %s: %w", Zone, err)
	}
	time.Local = loc
	return os.Setenv("TZ", Zone)
}

type Task struct {
	Key   string   // ai / trending / momoyu / douban
	At    string   // HH:MM，本地时间
	Files []string // reports/<日期>/ 下的候选文件名（glob），取最新的那个
}

// ⚠️ 相邻两档间隔 5 小时 5 分是有意的：订阅的用量限额按 5 小时滚动窗口重置，
// 隔满一个窗口才不互抢额度，多出的 5 分钟防止卡边界。
// 约束是**不小于**一个窗口——比 5 小时窄会共用窗口，比它宽是安全的。
// 改时间表后 Validate() 会核对，不自洽就拒绝启动。
//
// 16:40 与 21:45 由历史产出时刻定的，不要轻易改：16:40 单次触发让 Trending
// 的增量窗口天然对齐 24 小时，基线就是昨天同一时刻的快照。
//
// 时刻是 Zone（北京）时间，不是机器钟，见上面 Zone 的说明。
var All = []Task{
	{Key: "ai", At: "06:30", Files: []string{"ai-news.md"}},
	{Key: "douban", At: "11:35", Files: []string{"douban.md"}},
	{Key: "trending", At: "16:40", Files: []string{"github-trending.md", "github-trending_draft*.md"}},
	{Key: "momoyu", At: "21:45", Files: []string{"momoyu.md"}},
}

const (
	UsageWindowHours  = 5.0 // 用量窗口长度。换计费方式就改这里，时间表会跟着被校验
	SlotEdgeMarginMin = 5   // 额外余量，防止卡在窗口边界上
	CatchupMarginMin  = 30  // 补跑截止点 = 下一档开始前这么多分钟
	TaskTimeoutMin    = 30  // 单任务上限
)

func Find(key string) (Task, bool) {
	for _, t := range All {
		if t.Key == key {
			return t, true
		}
	}
	return Task{}, false
}

func Keys() []string {
	out := make([]string, len(All))
	for i, t := range All {
		out[i] = t.Key
	}
	return out
}

// Gaps 相邻两档的间隔（小时），含跨日那一段。
func Gaps() []float64 {
	mins := make([]int, len(All))
	for i, t := range All {
		var h, m int
		fmt.Sscanf(t.At, "%d:%d", &h, &m)
		mins[i] = h*60 + m
	}
	sort.Ints(mins)
	out := make([]float64, len(mins))
	for i, m := range mins {
		next := mins[(i+1)%len(mins)]
		out[i] = float64(((next-m)%(24*60)+24*60)%(24*60)) / 60
	}
	return out
}

// Validate 核对时间表仍然满足用量窗口假设。
//
// 写死的数字会随着改时间表悄悄失效，这个函数让「间隔」和「窗口长度」绑在一起：
// 改了 All 而没想清楚窗口，启动就会被拦下。
func Validate() []string {
	need := UsageWindowHours + float64(SlotEdgeMarginMin)/60
	gaps := Gaps()
	var problems []string
	min := gaps[0]
	for _, g := range gaps {
		if g < min {
			min = g
		}
		if g < need {
			problems = append(problems,
				fmt.Sprintf("有一档之后只隔 %.2fh，不足一个用量窗口（需 ≥ %.2fh）", g, need))
		}
	}
	if float64(CatchupMarginMin)/60 >= min {
		problems = append(problems, fmt.Sprintf(
			"补跑余量 %d 分钟 ≥ 最小间隔 %.2fh，补跑会越进下一档的窗口", CatchupMarginMin, min))
	}
	if float64(TaskTimeoutMin)/60 >= min {
		problems = append(problems, fmt.Sprintf(
			"单任务超时 %d 分钟 ≥ 最小间隔 %.2fh，超时任务会压到下一档", TaskTimeoutMin, min))
	}
	return problems
}

// DueAt 某一天里这一档的触发时刻。
func (t Task) DueAt(day time.Time) time.Time {
	var h, m int
	fmt.Sscanf(t.At, "%d:%d", &h, &m)
	return time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, day.Location())
}

// NextSlotAfter 时间表里紧跟其后的那一档；已是当天最后一档则取次日第一档。
// 算错会让最后一档的补跑窗口变成负数，结果是它永远立刻被判超时跳过。
func NextSlotAfter(at string, day time.Time) time.Time {
	times := make([]string, len(All))
	for i, t := range All {
		times[i] = t.At
	}
	sort.Strings(times)
	for _, s := range times {
		if s > at {
			return Task{At: s}.DueAt(day)
		}
	}
	return Task{At: times[0]}.DueAt(day.AddDate(0, 0, 1))
}
