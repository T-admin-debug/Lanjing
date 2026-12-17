package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- 自动打卡守护（多账号） ----------
type WatchState struct {
	mu        sync.Mutex
	running   bool
	stopCh    chan struct{}
	logs      []string
	done      map[string]bool      // key: accountID|yyyy-MM-dd|in|out
	lastTry   map[string]time.Time // key 同上，失败节流
	randOff   map[string]int       // key 同上，随机延迟秒
	pending   map[string]time.Time // 网络失败待补打: key -> 首次失败时间
	retryCount map[string]int     // key -> 已重试次数
}

var watcher = &WatchState{
	logs: []string{}, done: map[string]bool{},
	lastTry: map[string]time.Time{}, randOff: map[string]int{},
	pending: map[string]time.Time{}, retryCount: map[string]int{},
}

func wkey(accountID, day, kind string) string { return accountID + "|" + day + "|" + kind }

func (w *WatchState) logf(format string, a ...interface{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.logLocked(fmt.Sprintf(format, a...))
}

// 调用方已持锁
func (w *WatchState) logLocked(msg string) {
	line := time.Now().Format("15:04:05") + " " + msg
	w.logs = append(w.logs, line)
	if len(w.logs) > 400 {
		w.logs = w.logs[len(w.logs)-400:]
	}
}

// 重置某账号某类型今天的标记
func (w *WatchState) resetDayFor(accountID, kind string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	day := time.Now().Format("2006-01-02")
	k := wkey(accountID, day, kind)
	delete(w.done, k)
	delete(w.lastTry, k)
	delete(w.randOff, k)
	delete(w.pending, k)
	delete(w.retryCount, k)
	w.logLocked("[配置变更] 已重置账号 " + accountLabel(accountID) + " 今日 " + kind + " 标记")
}

// 删除账号时清理其所有标记
func (w *WatchState) resetAccount(accountID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for k := range w.done {
		if strings.HasPrefix(k, accountID+"|") {
			delete(w.done, k)
		}
	}
	for k := range w.lastTry {
		if strings.HasPrefix(k, accountID+"|") {
			delete(w.lastTry, k)
		}
	}
	for k := range w.randOff {
		if strings.HasPrefix(k, accountID+"|") {
			delete(w.randOff, k)
		}
	}
	for k := range w.pending {
		if strings.HasPrefix(k, accountID+"|") {
			delete(w.pending, k)
		}
	}
	for k := range w.retryCount {
		if strings.HasPrefix(k, accountID+"|") {
			delete(w.retryCount, k)
		}
	}
}

func accountLabel(id string) string {
	a := getAccount(id)
	if a == nil {
		return id
	}
	if a.Label != "" {
		return a.Label
	}
	if a.Config.User.Name != "" {
		return a.Config.User.Name
	}
	return a.Config.User.Phone
}

// 到点触发一次打卡（按账号，带去重）
func tryPunch(accountID, kind string, c Config) {
	day := time.Now().Format("2006-01-02")
	key := wkey(accountID, day, kind)
	watcher.mu.Lock()
	if watcher.done[key] {
		watcher.mu.Unlock()
		return
	}
	interval := c.Default.RetryInterval
	if interval <= 0 {
		interval = 60
	}
	if last, ok := watcher.lastTry[key]; ok && time.Since(last) < time.Duration(interval)*time.Second {
		watcher.mu.Unlock()
		return
	}
	watcher.lastTry[key] = time.Now()
	watcher.mu.Unlock()

	label := "签到(上班)"
	if kind == "out" {
		label = "签退(下班)"
	}
	who := accountLabel(accountID)
	if c.Token == "" {
		watcher.logf("[%s] %s 无token，跳过", who, label)
		return
	}
	payload := buildPunchPayload(kind, c)
	resp, err := smbRequest("/hw-central/api/checkWork/v5/clockIn", "POST", payload, nil, c.Token)
	if err != nil {
		// 网络类错误（DNS/超时/连接）加入待补打队列，后续 tick 会自动重试
		watcher.mu.Lock()
		_, exists := watcher.pending[key]
		if !exists {
			watcher.pending[key] = time.Now()
			watcher.logLocked("[补打] " + who + " " + label + " 网络失败，已加入补打队列")
		}
		watcher.mu.Unlock()
		if !exists {
			saveRuntimeState() // 新加入补打队列，持久化
		}
		watcher.logf("[%s] %s 请求失败: %v", who, label, err)
		appendPunchLog(accountID, who, kind, "ERR "+err.Error())
		sendFeishu("❌ 打卡失败（网络）", "账号："+who+"\n"+projectLine(c)+"类型："+label+"\n原因："+err.Error()+"\n时间："+time.Now().Format("2006-01-02 15:04:05"))
		return
	}
	if resp.Code == 1 {
		watcher.mu.Lock()
		watcher.done[key] = true
		_, hadPending := watcher.pending[key]
		delete(watcher.pending, key) // 成功，清除补打标记
		watcher.mu.Unlock()
		if hadPending {
			saveRuntimeState() // 补打成功，持久化清除
		}
		clearTokenInvalid(accountID)
		watcher.logf("[✓] %s %s 成功", who, label)
		appendPunchLog(accountID, who, kind, "OK")
		sendFeishu("✅ 打卡成功", "账号："+who+"\n"+projectLine(c)+"类型："+label+"\n时间："+time.Now().Format("2006-01-02 15:04:05"))
	} else {
		msg := resp.Message
		if msg == "" {
			if m, ok := resp.Payload.(map[string]interface{}); ok {
				msg = fmt.Sprint(m["message"])
			}
		}
		if resp.Code == 9005 {
			markTokenInvalid(accountID, "token失效(9005)")
			watcher.logf("[%s] %s token已失效！请重新登录", who, label)
			appendPunchLog(accountID, who, kind, "FAIL 9005 token失效")
			sendFeishu("❌ 打卡失败", "账号："+who+"\n"+projectLine(c)+"类型："+label+"\n原因：token已失效(9005)，请重新登录\n时间："+time.Now().Format("2006-01-02 15:04:05"))
		} else {
			watcher.logf("[%s] %s 失败 code=%s msg=%s", who, label, fmt.Sprint(resp.Code), msg)
			appendPunchLog(accountID, who, kind, "FAIL "+fmt.Sprint(resp.Code)+" "+msg)
			sendFeishu("❌ 打卡失败", "账号："+who+"\n"+projectLine(c)+"类型："+label+"\n原因："+fmt.Sprint(resp.Code)+" "+msg+"\n时间："+time.Now().Format("2006-01-02 15:04:05"))
		}
	}
}

func punchLogPath() string {
	return filepath.Join(filepath.Dir(configPath), "logs", "punch.log")
}

func appendPunchLog(accountID, who, kind, status string) {
	logPath := punchLogPath()
	os.MkdirAll(filepath.Dir(logPath), 0755)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err == nil {
		// 格式: 时间 | accountID | 姓名 | in/out | 状态 | 备注
		f.WriteString(time.Now().Format("2006-01-02 15:04:05") + " | " + accountID + " | " + who + " | " + kind + " | " + status + "\n")
		f.Close()
	}
}

// 从 punch.log 读取今天的成功打卡，重建去重标记（守护重启不丢）
func loadDoneFromLog() {
	logPath := punchLogPath()
	f, err := os.Open(logPath)
	if err != nil {
		return
	}
	defer f.Close()
	today := time.Now().Format("2006-01-02")
	scanner := bufio.NewScanner(f)
	watcher.mu.Lock()
	defer watcher.mu.Unlock()
	count := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		parts := strings.Split(line, "|")
		if len(parts) < 5 {
			continue
		}
		ts := strings.TrimSpace(parts[0])
		if !strings.HasPrefix(ts, today) {
			continue
		}
		accountID := strings.TrimSpace(parts[1])
		kind := strings.TrimSpace(parts[3])
		status := strings.TrimSpace(parts[4])
		if status != "OK" || (kind != "in" && kind != "out") {
			continue
		}
		key := wkey(accountID, today, kind)
		watcher.done[key] = true
		count++
	}
	if count > 0 {
		watcher.logLocked("[恢复] 从日志载入今日已打卡记录 " + strconv.Itoa(count) + " 条")
	}
}

// 自动验证账号 token：每天两次，在 9:00-11:00 和 20:00-22:00 内各随机选一个时刻。
// 随机偏移按"日期+时段"确定性生成，重启后时刻不变，且每天每时段只验证一次。
func autoVerifyLoop(stop <-chan struct{}) {
	verifyAllAccounts := func() {
		acctMu.Lock()
		ids := []string{}
		for _, a := range store.Accounts {
			ids = append(ids, a.ID)
		}
		acctMu.Unlock()
		if len(ids) == 0 {
			return
		}
		watcher.logf("[自动验证] 开始验证 %d 个账号的登录状态", len(ids))
		for _, id := range ids {
			r := verifyOne(id)
			ok, _ := r["valid"].(bool)
			if ok {
				watcher.logf("[自动验证] %s 有效", r["label"])
			} else {
				watcher.logf("[自动验证] %s 失效: %v", r["label"], r["message"])
				sendFeishu("⚠️ 账号登录态失效", "账号："+fmt.Sprint(r["label"])+"\n原因："+fmt.Sprint(r["message"])+"\n请及时重新登录，否则无法自动打卡。\n时间："+time.Now().Format("2006-01-02 15:04:05"))
			}
		}
	}

	watcher.logf("[自动验证] 每日 9:00-11:00 / 20:00-22:00 各随机时刻验证一次")
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	verified := map[string]bool{} // "日期-时段" -> 已验证
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			now := time.Now()
			dateKey := now.Format("2006-01-02")
			// 两个时段：morning 起点9点、evening 起点20点，各2小时窗口
			for _, slot := range []struct {
				name  string
				start int // 起始小时
			}{{"am", 9}, {"pm", 20}} {
				key := dateKey + "-" + slot.name
				if verified[key] {
					continue
				}
				// 用日期+时段做种子，确定性生成 0~7199 秒偏移（2小时=7200秒）
				year, month, day := now.Date()
				h := int64(year)*10000 + int64(month)*100 + int64(day) + int64(slot.start)*1000000
				r := rand.New(rand.NewSource(h))
				off := r.Intn(7200)
				targetSec := slot.start*3600 + off
				curSec := now.Hour()*3600 + now.Minute()*60 + now.Second()
				if curSec >= targetSec && curSec < targetSec+60 { // 命中该分钟的30秒 tick
					verified[key] = true
					verifyAllAccounts()
				}
			}
			// 清理过期记录（只保留今天）
			for k := range verified {
				if !strings.HasPrefix(k, dateKey) {
					delete(verified, k)
				}
			}
		}
	}
}

// 守护主循环：遍历所有启用的账号
func watchLoop(stop <-chan struct{}) {
	watcher.logf("=== 自动打卡守护启动（多账号）===")
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			watcher.logf("=== 自动打卡守护已停止 ===")
			return
		case <-ticker.C:
			now := time.Now()
			acctMu.Lock()
			accounts := make([]Account, len(store.Accounts))
			copy(accounts, store.Accounts)
			acctMu.Unlock()
			for _, a := range accounts {
				if !a.Enabled || a.Config.Token == "" {
					continue
				}
				d := a.Config.Default
				for _, job := range []struct{ kind, hhmm string }{
					{"in", d.InTime}, {"out", d.OutTime},
				} {
					parts := strings.Split(job.hhmm, ":")
					if len(parts) != 2 {
						continue
					}
					var hh, mm int
					fmt.Sscanf(parts[0], "%d", &hh)
					fmt.Sscanf(parts[1], "%d", &mm)
					day := now.Format("2006-01-02")
					key := wkey(a.ID, day, job.kind)
					targetSec := hh*3600 + mm*60
					watcher.mu.Lock()
					off, ok := watcher.randOff[key]
					if !ok {
						off = rand.Intn(301)
						watcher.randOff[key] = off
					}
					watcher.mu.Unlock()
					curSec := now.Hour()*3600 + now.Minute()*60 + now.Second()
					// 触发窗口：设定时刻+随机延迟起，持续 5 分钟。
					// 成功后 done 去重不会重复打；失败则靠 60 秒节流每分钟重试，直到成功或超窗。
					if curSec >= targetSec+off && curSec < targetSec+off+300 {
						tryPunch(a.ID, job.kind, a.Config)
					}
				}
			}
			// 处理网络失败待补打
			processPending(accounts)
		}
	}
}

// 处理网络失败待补打：按账号配置的 retry/retry_interval 重试
func processPending(accounts []Account) {
	now := time.Now()
	type pt struct{ key, accountID, kind string }
	todo := []pt{}
	watcher.mu.Lock()
	for key, lastFail := range watcher.pending {
		parts := strings.Split(key, "|")
		if len(parts) != 3 {
			delete(watcher.pending, key)
			delete(watcher.retryCount, key)
			continue
		}
		// 找该账号的重试配置
		maxRetry, interval := 5, 60
		for i := range accounts {
			if accounts[i].ID == parts[0] {
				if accounts[i].Config.Default.Retry > 0 {
					maxRetry = accounts[i].Config.Default.Retry
				}
				if accounts[i].Config.Default.RetryInterval > 0 {
					interval = accounts[i].Config.Default.RetryInterval
				}
				break
			}
		}
		// 达到最大重试次数则放弃
		if watcher.retryCount[key] >= maxRetry {
			watcher.logLocked("[补打] " + accountLabel(parts[0]) + " 已达最大重试 " +
				strconv.Itoa(maxRetry) + " 次，放弃")
			delete(watcher.pending, key)
			delete(watcher.retryCount, key)
			continue
		}
		if now.Sub(lastFail) < time.Duration(interval)*time.Second {
			continue // 未到重试间隔
		}
		todo = append(todo, pt{key: key, accountID: parts[0], kind: parts[2]})
	}
	watcher.mu.Unlock()

	for _, t := range todo {
		var cfg *Config
		for i := range accounts {
			if accounts[i].ID == t.accountID {
				cfg = &accounts[i].Config
				break
			}
		}
		if cfg == nil || cfg.Token == "" {
			watcher.mu.Lock()
			delete(watcher.pending, t.key)
			delete(watcher.retryCount, t.key)
			watcher.mu.Unlock()
			continue
		}
		watcher.mu.Lock()
		done := watcher.done[t.key]
		watcher.mu.Unlock()
		if done {
			watcher.mu.Lock()
			delete(watcher.pending, t.key)
			delete(watcher.retryCount, t.key)
			watcher.mu.Unlock()
			continue
		}
		// 累加重试次数
		watcher.mu.Lock()
		watcher.retryCount[t.key]++
		cnt := watcher.retryCount[t.key]
		watcher.pending[t.key] = time.Now() // 更新最后失败时间，作为下次间隔基准
		watcher.mu.Unlock()
		watcher.logf("[补打] 第%d次重试 %s %s", cnt, accountLabel(t.accountID), func() string {
			if t.kind == "in" { return "签到" }; return "签退"
		}())
		tryPunch(t.accountID, t.kind, *cfg)
		saveRuntimeState()
	}
}

func handleWatchStart(w http.ResponseWriter, r *http.Request) {
	watcher.mu.Lock()
	if watcher.running {
		watcher.mu.Unlock()
		writeJSON(w, map[string]interface{}{"ok": true, "msg": "守护已在运行"})
		return
	}
	watcher.running = true
	watcher.stopCh = make(chan struct{})
	watcher.done = map[string]bool{}
	watcher.lastTry = map[string]time.Time{}
	watcher.randOff = map[string]int{}
	watcher.mu.Unlock()
	loadDoneFromLog() // 从日志恢复今天的去重标记
	watcher.mu.Lock()
	stop := watcher.stopCh
	watcher.mu.Unlock()
	safeGo("watchLoop", func(){ watchLoop(stop) })
	saveRuntimeState()
	writeJSON(w, map[string]interface{}{"ok": true, "msg": "守护已启动"})
}

func handleWatchStop(w http.ResponseWriter, r *http.Request) {
	watcher.mu.Lock()
	if !watcher.running {
		watcher.mu.Unlock()
		writeJSON(w, map[string]interface{}{"ok": true, "msg": "守护未运行"})
		return
	}
	watcher.running = false
	close(watcher.stopCh)
	watcher.mu.Unlock()
	saveRuntimeState()
	writeJSON(w, map[string]interface{}{"ok": true, "msg": "守护已停止"})
}

func handleWatchStatus(w http.ResponseWriter, r *http.Request) {
	watcher.mu.Lock()
	logs := append([]string{}, watcher.logs...)
	running := watcher.running
	watcher.mu.Unlock()
	// 各账号摘要
	acts := []map[string]interface{}{}
	acctMu.Lock()
	for _, a := range store.Accounts {
		acts = append(acts, map[string]interface{}{
			"id": a.ID, "label": a.Label, "enabled": a.Enabled,
			"in_time": a.Config.Default.InTime, "out_time": a.Config.Default.OutTime,
		})
	}
	acctMu.Unlock()
	writeJSON(w, map[string]interface{}{
		"running":  running,
		"logs":     logs,
		"once":     onceJobStatus(),
		"accounts": acts,
		"invalid":  allInvalidTokens(), // 守护发现的失效账号
	})
}

// ---------- 单次定时打卡（多任务并行） ----------
type OnceJob struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	At        string `json:"at"`
	Date      string `json:"date"`
	AccountID string `json:"account_id"`
	Active    bool   `json:"active"`
	Done      bool   `json:"done"`
	Msg       string `json:"msg"`
	RandOff   int    `json:"rand_off"`
	lastTry   time.Time // 上次尝试时间，用于失败重试节流
	stop      chan struct{}
}

var onceMu sync.Mutex
var onceJobs = map[string]*OnceJob{} // id -> job

func onceJobStatus() []map[string]interface{} {
	onceMu.Lock()
	defer onceMu.Unlock()
	out := []map[string]interface{}{}
	for _, j := range onceJobs {
		out = append(out, map[string]interface{}{
			"id": j.ID, "active": j.Active, "done": j.Done,
			"kind": j.Kind, "at": j.At, "date": j.Date,
			"account_id": j.AccountID, "who": accountLabel(j.AccountID),
			"msg": j.Msg, "rand_off": j.RandOff,
		})
	}
	return out
}

func doOncePunch(accountID, kind string, c Config) (bool, string) {
	payload := buildPunchPayload(kind, c)
	who := accountLabel(accountID)
	resp, err := smbRequest("/hw-central/api/checkWork/v5/clockIn", "POST", payload, nil, c.Token)
	if err != nil {
		appendPunchLog(accountID, who, kind, "ERR "+err.Error())
		return false, "请求失败: " + err.Error()
	}
	if resp.Code == 1 {
		appendPunchLog(accountID, who, kind, "OK")
		// 同步写入去重标记，避免守护随后重复打同一类型
		day := time.Now().Format("2006-01-02")
		watcher.mu.Lock()
		watcher.done[wkey(accountID, day, kind)] = true
		watcher.mu.Unlock()
		label := "签到(上班)"
		if kind == "out" {
			label = "签退(下班)"
		}
		sendFeishu("✅ 打卡成功（单次）", "账号："+who+"\n"+projectLine(c)+"类型："+label+"\n时间："+time.Now().Format("2006-01-02 15:04:05"))
		return true, label + " 成功"
	}
	msg := resp.Message
	if msg == "" {
		if m, ok := resp.Payload.(map[string]interface{}); ok {
			msg = fmt.Sprint(m["message"])
		}
	}
	appendPunchLog(accountID, who, kind, "FAIL "+fmt.Sprint(resp.Code)+" "+msg)
	return false, fmt.Sprintf("失败 code=%s msg=%s", fmt.Sprint(resp.Code), msg)
}

func parseHH(at string) int {
	parts := strings.Split(at, ":")
	if len(parts) != 2 { return 0 }
	var h int
	fmt.Sscanf(parts[0], "%d", &h)
	return h
}
func parseMM(at string) int {
	parts := strings.Split(at, ":")
	if len(parts) != 2 { return 0 }
	var m int
	fmt.Sscanf(parts[1], "%d", &m)
	return m
}

func onceLoop(jobID string, c Config) {
	onceMu.Lock()
	job := onceJobs[jobID]
	stop := job.stop
	onceMu.Unlock()
	if job == nil {
		return
	}
	watcher.logf("[单次] %s 已设定 %s %s %s，随机延迟 %d 秒",
		accountLabel(job.AccountID), job.Date, job.At, job.Kind, job.RandOff)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			now := time.Now()
			if now.Format("2006-01-02") != job.Date {
				continue
			}
			parts := strings.Split(job.At, ":")
			if len(parts) != 2 {
				continue
			}
			var hh, mm int
			fmt.Sscanf(parts[0], "%d", &hh)
			fmt.Sscanf(parts[1], "%d", &mm)
			targetSec := hh*3600 + mm*60 + job.RandOff
			curSec := now.Hour()*3600 + now.Minute()*60 + now.Second()
			// 触发窗口 5 分钟，失败后 60 秒节流重试，成功才移除任务
			if curSec >= targetSec && curSec < targetSec+300 {
				onceMu.Lock()
				shouldTry := job.lastTry.IsZero() || time.Since(job.lastTry) >= 60*time.Second
				if shouldTry {
					job.lastTry = time.Now()
				}
				onceMu.Unlock()
				if !shouldTry {
					continue
				}
				ok, msg := doOncePunch(job.AccountID, job.Kind, c)
				if ok {
					onceMu.Lock()
					job.Done = true
					job.Active = false
					job.Msg = msg
					delete(onceJobs, jobID) // 成功才移除
					onceMu.Unlock()
					saveRuntimeState()
					watcher.logf("[单次] %s %s", accountLabel(job.AccountID), msg)
					return
				}
				// 失败：保留任务，记录消息，窗口内继续重试
				onceMu.Lock()
				job.Msg = msg
				onceMu.Unlock()
				watcher.logf("[单次] %s 失败，将重试: %s", accountLabel(job.AccountID), msg)
			}
		}
	}
}

func handleOnceStart(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	var req struct {
		Kind string `json:"kind"`
		At   string `json:"at"`
		Date string `json:"date"`
	}
	b, _ := json.Marshal(body)
	json.Unmarshal(b, &req)
	if req.Kind != "in" && req.Kind != "out" {
		apiErr(w, "类型必须是 in/out"); return
	}
	parts := strings.Split(req.At, ":")
	if len(parts) != 2 {
		apiErr(w, "时间格式应为 HH:MM"); return
	}
	var hh, mm int
	n1, _ := fmt.Sscanf(parts[0], "%d", &hh)
	n2, _ := fmt.Sscanf(parts[1], "%d", &mm)
	if n1 != 1 || n2 != 1 || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		apiErr(w, "时间无效"); return
	}
	date := req.Date
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	if _, err := time.ParseInLocation("2006-01-02", date, time.Local); err != nil {
		apiErr(w, "日期格式应为 YYYY-MM-DD"); return
	}
	a := getAccount(id)
	if a == nil {
		apiErr(w, "账号不存在"); return
	}
	jobID := fmt.Sprintf("once_%d", time.Now().UnixNano())
	onceMu.Lock()
	job := &OnceJob{ID: jobID, Kind: req.Kind, At: req.At, Date: date,
		AccountID: a.ID, Active: true, RandOff: rand.Intn(301), stop: make(chan struct{})}
	onceJobs[jobID] = job
	onceMu.Unlock()
	saveRuntimeState()
	safeGo("onceLoop", func(){ onceLoop(jobID, a.Config) })
	writeJSON(w, map[string]interface{}{"ok": true, "msg": "单次任务已设定", "who": accountLabel(a.ID), "id": jobID})
}

func handleOnceCancel(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	jobID, _ := body["id"].(string)
	onceMu.Lock()
	canceled := 0
	for id, j := range onceJobs {
		if jobID == "" || id == jobID {
			close(j.stop)
			delete(onceJobs, id)
			canceled++
		}
	}
	onceMu.Unlock()
	saveRuntimeState()
	writeJSON(w, map[string]interface{}{"ok": true, "msg": "已取消 " + strconv.Itoa(canceled) + " 个任务"})
}
