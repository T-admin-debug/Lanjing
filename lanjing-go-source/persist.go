package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 持久化的运行状态（守护开关 + 单次任务）
type RuntimeState struct {
	WatchRunning bool            `json:"watch_running"`
	OnceJobs     []PersistOnce   `json:"once_jobs"`
	Pending      map[string]int64 `json:"pending"` // key -> 首次失败时间戳(Unix秒)
	ApproveJobs  []ApproveJob    `json:"approve_jobs"` // 自动审批队列
}

type PersistOnce struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	At        string `json:"at"`
	Date      string `json:"date"`
	AccountID string `json:"account_id"`
	RandOff   int    `json:"rand_off"`
}

var persistMu sync.Mutex

func runtimeStatePath() string {
	return filepath.Join(filepath.Dir(configPath), "runtime.json")
}

func saveRuntimeState() {
	// 收集当前状态
	st := RuntimeState{}

	watcher.mu.Lock()
	st.WatchRunning = watcher.running
	watcher.mu.Unlock()

	onceMu.Lock()
	for _, j := range onceJobs {
		if j.Active && !j.Done {
			st.OnceJobs = append(st.OnceJobs, PersistOnce{
				ID: j.ID, Kind: j.Kind, At: j.At, Date: j.Date,
				AccountID: j.AccountID, RandOff: j.RandOff,
			})
		}
	}
	onceMu.Unlock()

	// 收集待补打
	watcher.mu.Lock()
	st.Pending = map[string]int64{}
	for k, t := range watcher.pending {
		st.Pending[k] = t.Unix()
	}
	watcher.mu.Unlock()

	// 收集审批队列（只保留未完成的）
	approveMu.Lock()
	for _, j := range approveJobs {
		if j.Status == "pending" {
			st.ApproveJobs = append(st.ApproveJobs, *j)
		}
	}
	approveMu.Unlock()

	persistMu.Lock()
	defer persistMu.Unlock()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	atomicWriteFile(runtimeStatePath(), data)
}

func loadRuntimeState() RuntimeState {
	persistMu.Lock()
	defer persistMu.Unlock()
	var st RuntimeState
	data, err := os.ReadFile(runtimeStatePath())
	if err != nil {
		return st
	}
	json.Unmarshal(data, &st)
	return st
}

// 程序启动时恢复守护开关和单次任务
func restoreRuntime() {
	st := loadRuntimeState()

	// 恢复守护运行
	if st.WatchRunning {
		watcher.mu.Lock()
		watcher.running = true
		watcher.stopCh = make(chan struct{})
		watcher.done = map[string]bool{}
		watcher.lastTry = map[string]time.Time{}
		watcher.randOff = map[string]int{}
		watcher.pending = map[string]time.Time{}
		for k, ts := range st.Pending {
			watcher.pending[k] = time.Unix(ts, 0)
		}
		stop := watcher.stopCh
		watcher.mu.Unlock()
		loadDoneFromLog()
		safeGo("watchLoop", func(){ watchLoop(stop) })
		safeGo("autoVerify", func(){ autoVerifyLoop(stop) })
	}

	// 恢复审批队列（独立于守护开关，程序启动时总是恢复）
	approveMu.Lock()
	for i := range st.ApproveJobs {
		j := st.ApproveJobs[i]
		if j.Status == "pending" {
			approveJobs[j.AccountID+"|"+j.ApproveID] = &j
		}
	}
	approveMu.Unlock()

	// 恢复未完成的单次任务（只恢复日期还没过的）
	now := time.Now()
	today := now.Format("2006-01-02")
	restored := 0
	for _, p := range st.OnceJobs {
		if p.Date < today {
			continue // 过期任务不恢复
		}
		a := getAccount(p.AccountID)
		if a == nil {
			continue
		}
		onceMu.Lock()
		job := &OnceJob{ID: p.ID, Kind: p.Kind, At: p.At, Date: p.Date,
			AccountID: p.AccountID, RandOff: p.RandOff, Active: true, stop: make(chan struct{})}
		onceJobs[p.ID] = job
		onceMu.Unlock()
		safeGo("onceLoop", func(){ onceLoop(p.ID, a.Config) })
		restored++
	}

	if st.WatchRunning || restored > 0 {
		watcher.logf("[恢复] 守护=%v，单次任务恢复 %d 个", st.WatchRunning, restored)
	}
}
