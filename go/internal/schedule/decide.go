package schedule

import (
	"fmt"
	"time"

	"github.com/itswl/newsdesk/internal/engine"
	"github.com/itswl/newsdesk/internal/task"
)

type Action string

const (
	ActWait Action = "wait" // 还没到点，或今天已经处理完了
	ActRun  Action = "run"  // 该跑了（含补跑）
	ActMiss Action = "miss" // 错过了补跑窗口，标记跳过并告警
)

type Decision struct {
	Action Action
	Reason string
	Late   time.Duration // 比预定时刻晚了多久
	// Day 这一档归属哪一天。跨午夜补跑时是昨天（momoyu 21:45 的窗口开到
	// 次日 06:00）：日期一切到今天，判定就去看今天的 21:45，昨天的档既不跑
	// 也不报 miss，静默丢失。空 = 今天（旧调用方）。
	Day string
}

const maxAttempts = 3

// retryDelay 失败后隔多久再试。
//
// 只对「可能是一次性」的失败退避重试。配额/余额/凭据那三类等多久都一样，
// 由 giveUp 直接终结，不进这里。
func retryDelay(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 3 * time.Minute
	case 2:
		return 10 * time.Minute
	}
	return 30 * time.Minute
}

// offlineRetry 本机断网时隔多久再试一次。
//
// 断网不是这一档的错，不该吃三次重试的额度：11-06 晚上 Wi-Fi 从 19:41 掉到 22:07，
// 21:45 那档 momoyu 按 3、10 分钟的间隔三次全撞在断网里，21:59 放弃，网 22:07 就回来了。
// 断网期间每 10 分钟试一次（一次只是几秒的采集失败），直到补跑截止或当天结束。
const offlineRetry = 10 * time.Minute

// MarkOffline 把一次因本机断网而失败的结果改成「不算数」：次数退回去，记下断网，
// 下一次按 offlineRetry 再试。
func MarkOffline(st TaskState) TaskState {
	if st.Attempts > 0 {
		st.Attempts--
	}
	st.Offline = true
	// 断网不是终局失败形态：把终局标记摘掉，Decide 才不会按 Final 停手。
	// （调用方只应对非终局失败走 MarkOffline，见 loop 里 offline 的判定。）
	st.Final = false
	st.FailKind = ""
	st.Reason = trunc("本机连不上外网，不计入失败次数："+st.Reason, 400)
	return st
}

// isFinal 上一条记录是不是已终局：新记录有 Final 标记；旧状态文件里没有该
// 字段，次数满 maxAttempts 的同样按终局看（AfterRun 落盘前就是这么判的）。
func isFinal(st TaskState) bool {
	return st.Final || st.Attempts >= maxAttempts
}

func giveUp(f engine.Failure) bool {
	return f == engine.FailQuota || f == engine.FailBalance || f == engine.FailAuth ||
		f == engine.FailModeration
}

// Decide 判断某一档现在该不该跑。
//
// 这里是**睡眠补跑**的核心：判据不是「此刻是否等于预定时刻」，而是
// 「今天这一档该跑了吗、跑过了吗」。合盖睡过 16:40，18:00 唤醒后照样补上——
// 按时刻触发的调度器在这种场景下会静默丢一整档。
//
// 补跑有截止点：下一档开始前 CatchupMarginMin 分钟。越过去就不补了，
// 否则一个睡过头的任务会跟下一档挤进同一个用量窗口——正是那套间隔要避免的事。
func Decide(t task.Task, now time.Time, st TaskState) Decision {
	today := now.Format("2006-01-02")
	due := t.DueAt(now)
	late := now.Sub(due)

	// 先看昨天：最后一档（momoyu 21:45）的补跑窗口开到次日 06:00，午夜一过
	// 「今天」就变了，旧判定直接去看今天的 21:45，昨天的档永不补跑也不报
	// miss。窗口还开着就先把昨天的档跑掉；窗口已过且昨天留下的是非终局
	// 失败记录，判 miss 告警。昨天完全没记录的缺口不在这里报——由日终核对
	// 跨午夜补核（见 loop.audit），免得每天 00:00 对着空状态误报四条。
	if now.Before(due) {
		yTime := now.AddDate(0, 0, -1)
		yStr := yTime.Format("2006-01-02")
		if st.Date == yStr && st.Status != "ok" && st.Status != "skipped" {
			yDue := t.DueAt(yTime)
			yDeadline := task.NextSlotAfter(t.At, yTime).
				Add(-time.Duration(task.CatchupMarginMin) * time.Minute)
			if !now.After(yDeadline) {
				if st.Status == "failed" {
					if isFinal(st) {
						return Decision{Action: ActWait, Day: yStr,
							Reason: "昨天这一档已终局失败，不再补跑"}
					}
					if st.Offline {
						next := time.Unix(st.LastAttempt, 0).Add(offlineRetry)
						if now.Before(next) {
							return Decision{Action: ActWait, Day: yStr,
								Reason: fmt.Sprintf("昨天这一档上次失败时本机断网，%s 再试", next.Format("15:04"))}
						}
					} else if st.LastAttempt > 0 {
						next := time.Unix(st.LastAttempt, 0).Add(retryDelay(st.Attempts))
						if now.Before(next) {
							return Decision{Action: ActWait, Day: yStr,
								Reason: fmt.Sprintf("昨天这一档第 %d 次重试要等到 %s", st.Attempts+1, next.Format("15:04"))}
						}
					}
				}
				return Decision{Action: ActRun, Day: yStr, Late: now.Sub(yDue),
					Reason: fmt.Sprintf("补跑（昨日 %s 这一档，晚 %s）", t.At, round(now.Sub(yDue)))}
			}
			if st.Status == "failed" && !isFinal(st) {
				return Decision{Action: ActMiss, Day: yStr, Late: now.Sub(yDue),
					Reason: fmt.Sprintf("预定 %s，现在已晚 %s，越过补跑截止点 %s，本档跳过",
						t.At, round(now.Sub(yDue)), yDeadline.Format("15:04"))}
			}
		} else if st.Date != yStr {
			// 昨天没有记录、窗口还开着（只有最后一档的窗口会跨午夜）：补跑昨天。
			// 其余档的窗口都在昨天傍晚关掉，这里只会是 miss 或未到时刻，
			// 不在此处重复报——交给日终核对。
			yTime := now.AddDate(0, 0, -1)
			yDeadline := task.NextSlotAfter(t.At, yTime).
				Add(-time.Duration(task.CatchupMarginMin) * time.Minute)
			if !now.After(yDeadline) {
				yDue := t.DueAt(yTime)
				return Decision{Action: ActRun, Day: yTime.Format("2006-01-02"), Late: now.Sub(yDue),
					Reason: fmt.Sprintf("补跑（昨日 %s 这一档，晚 %s）", t.At, round(now.Sub(yDue)))}
			}
		}
		return Decision{Action: ActWait, Day: today, Reason: "未到时刻"}
	}

	if st.Date == today {
		switch st.Status {
		case "ok", "skipped":
			return Decision{Action: ActWait, Day: today, Reason: "今天已处理"}
		case "failed":
			if isFinal(st) {
				// Final 落盘后 Decide 才真的停手：以前只看 attempts，配额类
				// 第一次失败就被拉去重试到第 3 次（见 TaskState.Final）。
				return Decision{Action: ActWait, Day: today,
					Reason: fmt.Sprintf("今天已失败 %d 次（%s），已终局，不再重试", st.Attempts, finalWhy(st))}
			}
			if st.Offline {
				next := time.Unix(st.LastAttempt, 0).Add(offlineRetry)
				if now.Before(next) {
					return Decision{Action: ActWait, Day: today,
						Reason: fmt.Sprintf("上次失败时本机断网，%s 再试", next.Format("15:04"))}
				}
				break
			}
			if st.LastAttempt > 0 {
				next := time.Unix(st.LastAttempt, 0).Add(retryDelay(st.Attempts))
				if now.Before(next) {
					return Decision{Action: ActWait, Day: today,
						Reason: fmt.Sprintf("第 %d 次重试要等到 %s", st.Attempts+1, next.Format("15:04"))}
				}
			}
		}
	}

	deadline := task.NextSlotAfter(t.At, now).Add(-time.Duration(task.CatchupMarginMin) * time.Minute)
	if now.After(deadline) {
		if st.Date == today && st.Status == "failed" && !isFinal(st) {
			// 非终局失败错过了补跑窗口：以前这里写「已经告过警」直接等，
			// 但非终局失败在 runOne 里从不告警——状态永远停在 failed/1，
			// 只能靠日终核对兜底。判 miss，告警一次并落 skipped。
			return Decision{Action: ActMiss, Day: today, Late: late,
				Reason: fmt.Sprintf("预定 %s，已失败 %d 次，又越过补跑截止点 %s，本档跳过",
					t.At, st.Attempts, deadline.Format("15:04"))}
		}
		if st.Date == today && st.Status == "failed" {
			// 已经试过了、也已经告过警（终局时），这里只是不再重试
			return Decision{Action: ActWait, Day: today, Reason: "已过补跑窗口", Late: late}
		}
		return Decision{Action: ActMiss, Day: today, Late: late,
			Reason: fmt.Sprintf("预定 %s，现在已晚 %s，越过补跑截止点 %s，本档跳过",
				t.At, round(late), deadline.Format("15:04"))}
	}

	why := "到点"
	if late > 2*time.Minute {
		why = fmt.Sprintf("补跑（晚 %s）", round(late))
	}
	if st.Date == today && st.Status == "failed" {
		why = fmt.Sprintf("第 %d 次重试", st.Attempts+1)
		if st.Offline {
			why = "断网后重试"
		}
	}
	return Decision{Action: ActRun, Day: today, Reason: why, Late: late}
}

// finalWhy 终局原因的人话版，给 Decide 的理由与状态展示用。
func finalWhy(st TaskState) string {
	if st.FailKind != "" {
		label, _ := engine.Failure(st.FailKind).Hint()
		if label != "" && label != "失败" {
			return label
		}
	}
	return "已达重试上限"
}

// AfterRun 把一次运行的结果折成新的任务状态。
func AfterRun(prev TaskState, day string, kind engine.Kind, f engine.Failure,
	err error, late time.Duration, now time.Time) (TaskState, bool) {

	st := TaskState{Date: day, Engine: string(kind), LastAttempt: now.Unix(),
		Finished: now.Format(time.RFC3339), LateHours: late.Hours()}
	if prev.Date == day {
		st.Attempts = prev.Attempts
	}
	st.Attempts++
	if err == nil {
		st.Status = "ok"
		return st, false
	}
	st.Status = "failed"
	st.Reason = trunc(err.Error(), 400)
	final := giveUp(f) || st.Attempts >= maxAttempts
	// 终局必须落盘：只靠返回值的话下一轮 Decide 看不到，配额类失败会被
	// 当普通失败重试满 3 次（TaskState.Final）。
	st.Final = final
	st.FailKind = string(f)
	return st, final
}

func round(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	}
	return fmt.Sprintf("%.1f 小时", d.Hours())
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
