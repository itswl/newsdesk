package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/itswl/newsdesk/internal/config"
	"github.com/itswl/newsdesk/internal/engine"
	"github.com/itswl/newsdesk/internal/store"
	"github.com/itswl/newsdesk/internal/task"
	"github.com/itswl/newsdesk/internal/translate"
)

// 分阶段错误哨兵。调度器靠它们分辨「断网不计失败」适不适用于这次失败：
// 建站/自检是本地步骤、发布失败重跑整档等于重烧一次模型——三者都不该被
// 断网探测顺手抹成「不计次数」（见 schedule.loop 的 offline 判定）。
var (
	ErrSite    = errors.New("建站失败")
	ErrLeak    = errors.New("凭据自检失败")
	ErrPublish = errors.New("发布失败")
)

// DoneMarkerPath 一档完整跑通（含发布）后由宿主侧写的完成标记。
//
// 调度器的对账（schedule.reconcile）认它，不认「报告文件存在」：报告写出后
// 建站/自检/发布失败时报告也在，按报告对账会把失败翻成成功、永不重试。
// 标记放在 state/ 而不是 reports/——reports/ 分析层写得进，标记也能伪造。
func DoneMarkerPath(root, date, key string) string {
	return filepath.Join(root, "state", "done", date+"-"+key+".ok")
}

// WriteDoneMarker 落一档的完成标记。
func WriteDoneMarker(root, date, key string) error {
	p := DoneMarkerPath(root, date, key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(time.Now().Format(time.RFC3339)+"\n"), 0o644)
}

// DoneFresh 完成标记存在且不早于 due（这一档的预定時刻）吗。
func DoneFresh(root, date, key string, due time.Time) bool {
	fi, err := os.Lstat(DoneMarkerPath(root, date, key))
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return false
	}
	return !fi.ModTime().Before(due)
}

// MarkAllDone 给所有有报告的（日期，任务）补完成标记。Republish 全站发布
// 成功后用：它不调模型，但「报告已发布」这件事对当天每一档都成立。
func MarkAllDone(root string) error {
	ents, err := os.ReadDir(filepath.Join(root, "reports"))
	if err != nil {
		return err
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		for _, t := range task.All {
			if _, ok := ReportPath(root, e.Name(), t); ok {
				if err := WriteDoneMarker(root, e.Name(), t.Key); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// acquireTaskLock 同一（日期，任务）不允许两个 Run 并发：手动 run 与调度器
// 撞上时，轻则互踩临时目录与站点目录，重则向同一桶重复发布。锁只在成功
// 建锁时持有；pid 已死视为残留，接管一次。
func acquireTaskLock(root, date, key string) (func(), error) {
	p := filepath.Join(root, "state", fmt.Sprintf("run-%s-%s.lock", date, key))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	for try := 0; try < 2; try++ {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return func() {
				if raw, err := os.ReadFile(p); err == nil &&
					strings.TrimSpace(string(raw)) == strconv.Itoa(os.Getpid()) {
					_ = os.Remove(p)
				}
			}, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		pid := 0
		if raw, rerr := os.ReadFile(p); rerr == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		if pid > 0 && syscall.Kill(pid, 0) == nil {
			return nil, fmt.Errorf("同一任务已有在跑的进程（pid %d，%s %s），不并发重复跑", pid, date, key)
		}
		_ = os.Remove(p) // 持有者已死（或 pid 读不出来）：残留锁，接管
	}
	return nil, fmt.Errorf("抢不到 %s %s 的运行锁", date, key)
}

type Options struct {
	Root, Home string
	Cfg        *config.Config
	Task       task.Task
	Date       string
	Engine     string // 覆盖配置里的 ENGINE；空 = 用配置
	SkipFetch  bool
	SkipSite   bool
	DryPublish bool
	Log        io.Writer // 额外的日志去向；总会同时写 logs/<日期>-<任务>.log
}

type Result struct {
	Task     string
	Date     string
	Report   string
	Engine   engine.Kind
	Failure  engine.Failure
	Output   string
	Duration time.Duration
	LogPath  string
	// Usage 模型调用的用量；FellBack / PrimaryFailure 见 AnalyzeResult。
	Usage          engine.Usage
	FellBack       bool
	PrimaryFailure engine.Failure
	// Translate 英文翻译的用量。它每天都走兜底那套按量付费配置，不管分析用的是谁。
	Translate translate.Usage
}

// Run 跑完一个任务的全流程。
//
// 顺序是有理由的：自检在发布之前，发布在最后。把自检放到发布之后等于没有自检。
func Run(ctx context.Context, o Options) (res Result, err error) {
	start := time.Now()
	if o.Date == "" {
		o.Date = store.Today()
	}
	res = Result{Task: o.Task.Key, Date: o.Date}

	// 整档总时限：每引擎的 TaskTimeoutMin 只管单次调用，一档卡住能无限拖。
	// 调用方已带截止（如测试）就不叠加。
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(task.OverallTimeoutMin)*time.Minute)
		defer cancel()
	}
	unlock, lerr := acquireTaskLock(o.Root, o.Date, o.Task.Key)
	if lerr != nil {
		return res, lerr
	}
	defer unlock()

	logPath := filepath.Join(o.Root, "logs", fmt.Sprintf("%s-%s.log", o.Date, o.Task.Key))
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return res, err
	}
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return res, err
	}
	defer lf.Close()
	res.LogPath = logPath

	var out io.Writer = lf
	if o.Log != nil {
		out = io.MultiWriter(lf, o.Log)
	}
	// 失败原因要落在本档日志里。以前只有调度器那边记一句，本档日志停在「采集 用时 6s」，
	// 单看它不知道这一档是成了还是挂了、挂在哪（11-06 momoyu）。
	defer func() {
		if err != nil {
			fmt.Fprintf(out, "===== %s %s 失败：%v =====\n", o.Date, o.Task.Key, err)
		}
	}()
	step := func(n int, name string) func() {
		started := time.Now()
		fmt.Fprintf(out, "\n[%s] %d/6 %s  %s\n",
			o.Task.Key, n, name, time.Now().Format("15:04:05"))
		return func() {
			fmt.Fprintf(out, "  %s 用时 %s\n", name, time.Since(started).Round(time.Second))
		}
	}
	fmt.Fprintf(out, "\n===== %s %s 开始 =====\n", o.Date, o.Task.Key)

	st := store.New(o.Root)

	if !o.SkipFetch {
		done := step(1, "采集")
		err := Collect(ctx, o.Task.Key, o.Date, o.Cfg, st, out)
		done()
		if err != nil {
			return res, fmt.Errorf("采集失败: %w", err)
		}
		done = step(2, "跨期比对")
		err = History(o.Task.Key, o.Date, st, out)
		done()
		if err != nil {
			// 首期没有历史是正常的，不该因此整档不跑
			fmt.Fprintf(out, "  跨期比对跳过：%v\n", err)
		}
	} else {
		fmt.Fprintf(out, "[%s] 跳过采集，直接用已有数据\n", o.Task.Key)
	}

	done := step(3, "模型分析")
	// ai 的新旧、出处、口径由代码定（history.JudgeAI / ArrangeAI）：分析前把判定写进 digest，
	// 分析后按模型标的〔编号〕排版。跳过采集时也要做——digest 可能是旧代码写的。
	// 两步出错都不拦着发布：最坏是退回模型自己写的样子。
	if o.Task.Key == "ai" {
		if err := annotateAI(st, o.Date, out); err != nil {
			fmt.Fprintf(out, "  ⚠ 新旧判定失败，digest 没有标签：%v\n", err)
		}
	}
	ar, err := Analyze(ctx, o.Task, o.Date, o.Cfg, o.Root, o.Home, out, o.Engine)
	if err == nil && o.Task.Key == "ai" {
		if p, ok := ReportPath(o.Root, o.Date, o.Task); ok {
			if err := arrangeAI(st, o.Date, p, out); err != nil {
				fmt.Fprintf(out, "  ⚠ 排版失败，照模型写的原样发布：%v\n", err)
			}
		}
	}
	done()
	res.Engine, res.Failure, res.Output = ar.Engine, ar.Failure, ar.Output
	res.Usage, res.FellBack, res.PrimaryFailure = ar.Usage, ar.FellBack, ar.PrimaryFailure
	if err != nil {
		res.Duration = time.Since(start)
		return res, err
	}
	res.Report, _ = ReportPath(o.Root, o.Date, o.Task)
	fmt.Fprintf(out, "  报告: %s\n", st.RelTo(res.Report))

	if o.SkipSite {
		res.Duration = time.Since(start)
		fmt.Fprintf(out, "===== %s %s 完成（未建站）=====\n", o.Date, o.Task.Key)
		return res, nil
	}

	done = step(4, "翻译")
	res.Translate, err = Translate(ctx, o.Root, o.Date, o.Cfg, out)
	done()
	if err != nil {
		// 翻译失败不该让今天的简体站也发不出去
		fmt.Fprintf(out, "  翻译失败，英文版本将缺这一天：%v\n", err)
	}

	done = step(5, "建站 + 自检")
	localDir, publicDir, err := Site(o.Root, o.Cfg, out)
	if err != nil {
		done()
		res.Duration = time.Since(start)
		return res, fmt.Errorf("%w: %w", ErrSite, err)
	}
	dirs := []string{localDir, filepath.Join(o.Root, "reports")}
	if publicDir != "" && publicDir != localDir {
		dirs = append(dirs, publicDir)
	}
	if err := LeakGate(o.Root, o.Cfg, out, dirs...); err != nil {
		done()
		res.Duration = time.Since(start)
		return res, fmt.Errorf("%w: %w", ErrLeak, err)
	}
	done()

	done = step(6, "发布")
	if err := Publish(ctx, o.Root, publicDir, o.Cfg, o.DryPublish, out); err != nil {
		done()
		res.Duration = time.Since(start)
		return res, fmt.Errorf("%w: %w", ErrPublish, err)
	}
	done()
	if !o.DryPublish {
		// 完整跑通才落完成标记——调度器对账认它，不认报告文件存在。
		// dry-run 不写：那次明确没真发布，写了会让调度器跳过真跑。
		if merr := WriteDoneMarker(o.Root, o.Date, o.Task.Key); merr != nil {
			fmt.Fprintf(out, "  ⚠ 完成标记写入失败（对账可能重跑这一档）：%v\n", merr)
		}
	}

	res.Duration = time.Since(start)
	fmt.Fprintf(out, "===== %s %s 完成，用时 %s =====\n",
		o.Date, o.Task.Key, res.Duration.Round(time.Second))
	return res, nil
}
