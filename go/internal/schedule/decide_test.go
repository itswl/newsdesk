package schedule

import (
	"errors"
	"testing"
	"time"

	"github.com/itswl/newsdesk/internal/engine"
	"github.com/itswl/newsdesk/internal/task"
)

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
	if err != nil {
		panic(err)
	}
	return t
}

var trending, _ = task.Find("trending") // 16:40，下一档 21:45

func TestDecideNotYetDue(t *testing.T) {
	d := Decide(trending, at("2026-09-17 16:39"), TaskState{})
	if d.Action != ActWait {
		t.Fatalf("到点前应等待，得到 %s（%s）", d.Action, d.Reason)
	}
}

func TestDecideOnTime(t *testing.T) {
	d := Decide(trending, at("2026-09-17 16:40"), TaskState{})
	if d.Action != ActRun {
		t.Fatalf("到点应运行，得到 %s", d.Action)
	}
}

// 合盖睡过一整档，唤醒后必须补上——这是整个调度器存在的理由。
func TestDecideCatchupAfterSleep(t *testing.T) {
	d := Decide(trending, at("2026-09-17 19:30"), TaskState{})
	if d.Action != ActRun {
		t.Fatalf("睡过头后应补跑，得到 %s（%s）", d.Action, d.Reason)
	}
	if d.Late < 2*time.Hour {
		t.Fatalf("迟到时长算错：%v", d.Late)
	}
}

// 补跑不能越过下一档：21:45 减 30 分钟 = 21:15 之后就不补了，
// 否则两个任务挤进同一个用量窗口。
func TestDecideCatchupDeadline(t *testing.T) {
	if d := Decide(trending, at("2026-09-17 21:14"), TaskState{}); d.Action != ActRun {
		t.Fatalf("截止点前应仍可补跑，得到 %s", d.Action)
	}
	d := Decide(trending, at("2026-09-17 21:20"), TaskState{})
	if d.Action != ActMiss {
		t.Fatalf("越过截止点应判错过，得到 %s（%s）", d.Action, d.Reason)
	}
}

// 当天最后一档的下一档是次日第一档，算错会让它的补跑窗口变成负数、永远立刻超时。
func TestDecideLastSlotWrapsToNextDay(t *testing.T) {
	momoyu, _ := task.Find("momoyu") // 21:45，下一档是次日 06:30
	if d := Decide(momoyu, at("2026-09-17 23:59"), TaskState{}); d.Action != ActRun {
		t.Fatalf("当天最后一档在午夜前应仍可补跑，得到 %s（%s）", d.Action, d.Reason)
	}
}

func TestDecideAlreadyDone(t *testing.T) {
	d := Decide(trending, at("2026-09-17 17:00"), TaskState{Date: "2026-09-17", Status: "ok"})
	if d.Action != ActWait {
		t.Fatalf("今天跑过了就不该再跑，得到 %s", d.Action)
	}
}

func TestDecideYesterdayDoneDoesNotBlockToday(t *testing.T) {
	d := Decide(trending, at("2026-09-17 16:45"), TaskState{Date: "2026-09-16", Status: "ok"})
	if d.Action != ActRun {
		t.Fatalf("昨天的成功记录不该挡住今天，得到 %s", d.Action)
	}
}

func TestDecideRetryBackoff(t *testing.T) {
	last := at("2026-09-17 16:45")
	st := TaskState{Date: "2026-09-17", Status: "failed", Attempts: 1, LastAttempt: last.Unix()}
	if d := Decide(trending, last.Add(time.Minute), st); d.Action != ActWait {
		t.Fatalf("退避期内不该立刻重试，得到 %s", d.Action)
	}
	if d := Decide(trending, last.Add(5*time.Minute), st); d.Action != ActRun {
		t.Fatalf("退避期过后应重试，得到 %s（%s）", d.Action, d.Reason)
	}
}

func TestDecideStopsAfterMaxAttempts(t *testing.T) {
	st := TaskState{Date: "2026-09-17", Status: "failed", Attempts: maxAttempts,
		LastAttempt: at("2026-09-17 16:45").Unix()}
	if d := Decide(trending, at("2026-09-17 18:00"), st); d.Action != ActWait {
		t.Fatalf("到上限后应停手，得到 %s", d.Action)
	}
}

// ⚠️ 终局要落盘：以前 Final 只在 AfterRun 返回值里，Decide 看不到，
// 配额失败 attempts=1、3 分钟后仍被拉去重试，一路烧到第 3 次并重复告警。
func TestFinalFailureIsPersistedAndStopsRetries(t *testing.T) {
	now := at("2026-09-17 16:50")
	st, final := AfterRun(TaskState{}, "2026-09-17", "claude", engine.FailQuota, errors.New("quota"), 0, now)
	if !final || !st.Final || st.FailKind != "quota" {
		t.Fatalf("终局没有落进状态：%+v final=%v", st, final)
	}
	if d := Decide(trending, now.Add(3*time.Minute), st); d.Action != ActWait {
		t.Fatalf("终局后不该重试，得到 %s（%s）", d.Action, d.Reason)
	}
	// 普通失败第一次不终局，照常退避重试
	st2, _ := AfterRun(TaskState{}, "2026-09-17", "claude", engine.FailOther, errors.New("x"), 0, now)
	if st2.Final {
		t.Fatal("普通失败第一次不该终局")
	}
}

// 最后一档睡过午夜：补跑窗口开到次日 06:00，午夜后应补昨天的档、
// 按昨天的日期归属，而不是去看今天 21:45 就等到明天。
func TestDecideCatchupYesterdayAfterMidnight(t *testing.T) {
	momoyu, _ := task.Find("momoyu") // 21:45，窗口到次日 06:00
	d := Decide(momoyu, at("2026-09-18 00:30"), TaskState{})
	if d.Action != ActRun || d.Day != "2026-09-17" {
		t.Fatalf("午夜后应补跑昨天的档，得到 %s day=%s（%s）", d.Action, d.Day, d.Reason)
	}
	// 窗口过了（06:30 之后今天 ai 的时刻也过了）：昨天留下的非终局失败判 miss
	st := TaskState{Date: "2026-09-17", Status: "failed", Attempts: 1,
		LastAttempt: at("2026-09-17 22:00").Unix()}
	d = Decide(momoyu, at("2026-09-18 05:59"), st)
	if d.Action != ActRun || d.Day != "2026-09-17" {
		t.Fatalf("窗口内（06:00 前）应补跑昨天的档，得到 %s day=%s（%s）", d.Action, d.Day, d.Reason)
	}
	d = Decide(momoyu, at("2026-09-18 06:01"), st)
	// 06:01 已过截止（06:00），但此时已过今天第一档 ai（06:30 未到）——
	// 仍在「今天 momoyu 未到点」分支：非终局失败应判 miss。
	if d.Action != ActMiss || d.Day != "2026-09-17" {
		t.Fatalf("越过截止应判昨天 miss，得到 %s day=%s（%s）", d.Action, d.Day, d.Reason)
	}
}

// 配额/余额/凭据这三类重试帮不上忙，第一次失败就该终局。
func TestAfterRunGivesUpOnHardFailures(t *testing.T) {
	now := at("2026-09-17 16:50")
	for _, f := range []engine.Failure{engine.FailQuota, engine.FailBalance, engine.FailAuth} {
		st, final := AfterRun(TaskState{}, "2026-09-17", "claude", f, errors.New("x"), 0, now)
		if !final {
			t.Fatalf("%s 应当立即终局", f)
		}
		if st.Status != "failed" || st.Attempts != 1 {
			t.Fatalf("%s 状态不对：%+v", f, st)
		}
	}
	_, final := AfterRun(TaskState{}, "2026-09-17", "claude", engine.FailOther, errors.New("x"), 0, now)
	if final {
		t.Fatal("一般失败第一次不该终局，应当重试")
	}
}

func TestAfterRunAccumulatesAttempts(t *testing.T) {
	now := at("2026-09-17 16:50")
	prev := TaskState{Date: "2026-09-17", Status: "failed", Attempts: 2}
	st, final := AfterRun(prev, "2026-09-17", "claude", engine.FailOther, errors.New("x"), 0, now)
	if st.Attempts != 3 || !final {
		t.Fatalf("第三次失败应终局：%+v final=%v", st, final)
	}
	// 跨天要清零，不然昨天的失败次数会把今天第一次就顶到上限
	st2, _ := AfterRun(prev, "2026-09-18", "claude", engine.FailOther, errors.New("x"), 0, now)
	if st2.Attempts != 1 {
		t.Fatalf("跨天应从 1 开始，得到 %d", st2.Attempts)
	}
}

// 断网造成的失败不计次数，隔 offlineRetry 再试，次数用不完；之后一次普通失败照常计数。
//
// ⚠️ 11-06 晚上 Wi-Fi 从 19:41 掉到 22:07，21:45 那档 momoyu 按 3、10 分钟的间隔三次全撞在
// 断网里，21:59 当天放弃，网 22:07 就回来了。
func TestOfflineFailureDoesNotUseUpRetries(t *testing.T) {
	down := errors.New("采集失败: momoyu 连不上：dial tcp: lookup example.invalid: no such host")
	now := at("2026-09-17 16:40")
	st := TaskState{}
	for i := 0; i < maxAttempts+2; i++ {
		if d := Decide(trending, now, st); d.Action != ActRun {
			t.Fatalf("断网失败 %d 次之后应当还会再试，得到 %s（%s）", i, d.Action, d.Reason)
		}
		next, final := AfterRun(st, "2026-09-17", "", "", down, 0, now)
		st = MarkOffline(next)
		if final || st.Attempts != 0 || !st.Offline {
			t.Fatalf("断网失败不该计数：final=%v attempts=%d offline=%v", final, st.Attempts, st.Offline)
		}
		if d := Decide(trending, now.Add(offlineRetry-time.Minute), st); d.Action != ActWait {
			t.Fatalf("断网后 %s 内不该重试，得到 %s", offlineRetry, d.Action)
		}
		now = now.Add(offlineRetry)
	}
	next, _ := AfterRun(st, "2026-09-17", "", "", errors.New("HTTP 500"), 0, now)
	if next.Attempts != 1 || next.Offline {
		t.Errorf("网回来之后的普通失败要照常计数：attempts=%d offline=%v", next.Attempts, next.Offline)
	}
}
