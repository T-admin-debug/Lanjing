package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ---------- 配置结构 ----------
type UserInfo struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Phone      string `json:"phone"`
	EmployeeID string `json:"employee_id"`
	Dept       string `json:"dept"`
	CompanyID  string `json:"company_id"`
	Company    string `json:"company"`
}

type Defaults struct {
	AttendanceType    int     `json:"attendance_type"`
	ProjectID         string  `json:"project_id"`
	ProjectName       string  `json:"project_name"`  // 项目名称（选项目时自动写入，飞书通知用）
	ProjectType       int     `json:"project_type"`
	SowFlag           int     `json:"sow_flag"`
	TaskID            string  `json:"task_id"`
	JobContent        string  `json:"job_content"`
	Deliverables      string  `json:"deliverables"`
	DeliverablesStatus string `json:"deliverables_status"`
	ClockInGroup      int     `json:"clock_in_group"`
	LocationText      string  `json:"location_text"`
	Latitude          float64 `json:"latitude"`
	Longitude         float64 `json:"longitude"`
	InTime            string  `json:"in_time"`
	OutTime           string  `json:"out_time"`
	Retry             int     `json:"retry"`
	RetryInterval     int     `json:"retry_interval"`
}

type Config struct {
	Token        string   `json:"token"`
	RefreshToken string   `json:"refresh_token"`
	User         UserInfo `json:"user"`
	Default      Defaults `json:"default"`
}

var configPath string

func defaultConfig() Config {
	return Config{
		Default: Defaults{
			AttendanceType: 1, ClockInGroup: 1,
			LocationText: "江苏省南京市鼓楼区宁海路街道万谷硅巷",
			Latitude: 32.0603, Longitude: 118.7804,
			InTime: "08:30", OutTime: "18:00",
			Retry: 5, RetryInterval: 60, JobContent: "",
		},
	}
}

// ---------- 工具 ----------
func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func apiErr(w http.ResponseWriter, msg string) {
	writeJSON(w, map[string]interface{}{"ok": false, "error": msg})
}

// 从 query 或 body 取 id（兼容两种传法）
func reqID(r *http.Request, body map[string]interface{}) string {
	id := r.URL.Query().Get("id")
	if id == "" && body != nil {
		if v, ok := body["id"].(string); ok {
			id = v
		}
	}
	return id
}

// 读 JSON body 到 map（容错）
func readBodyMap(r *http.Request) map[string]interface{} {
	var m map[string]interface{}
	json.NewDecoder(r.Body).Decode(&m)
	return m
}

// 从 sso/login 返回的 payload 里找含 bwToken 的 dict
func extractUserinfo(payload interface{}) map[string]interface{} {
	m, ok := payload.(map[string]interface{})
	if !ok {
		return nil
	}
	if _, ok := m["bwToken"]; ok {
		return m
	}
	for _, key := range []string{"data", "userInfo", "user", "result"} {
		if v, ok := m[key]; ok {
			if sub, ok := v.(map[string]interface{}); ok {
				if _, ok := sub["bwToken"]; ok {
					return sub
				}
			}
			if str, ok := v.(string); ok {
				var sub map[string]interface{}
				if json.Unmarshal([]byte(str), &sub) == nil {
					if _, ok := sub["bwToken"]; ok {
						return sub
					}
				}
			}
		}
	}
	return nil
}

// 只更新 user 字段，不动 token（用于 getLoginInfo 这类不含 token 的返回）
func applyUserFieldsTo(c *Config, info map[string]interface{}) {
	gs := func(k string) string {
		if v, ok := info[k]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}
	ci, _ := info["companyInfo"].(map[string]interface{})
	c.User = UserInfo{
		ID: gs("id"), Name: gs("chineseName"), Phone: gs("phone"),
		EmployeeID: gs("employeeId"), Dept: gs("deptName"),
		CompanyID: fmt.Sprint(ci["companyId"]), Company: fmt.Sprint(ci["companyName"]),
	}
}

func applyUserinfoTo(c *Config, info map[string]interface{}) {
	gs := func(k string) string {
		if v, ok := info[k]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}
	if t := gs("bwToken"); t != "" {
		c.Token = t
	}
	if t := gs("refreshToken"); t != "" {
		c.RefreshToken = t
	}
	applyUserFieldsTo(c, info)
}

// 解析项目列表
func parseProjects(payload interface{}) []map[string]string {
	out := []map[string]string{}
	var items []interface{}
	switch v := payload.(type) {
	case []interface{}:
		items = v
	case map[string]interface{}:
		for _, k := range []string{"data", "list", "records", "projects"} {
			if vv, ok := v[k]; ok {
				switch x := vv.(type) {
				case []interface{}:
					items = x
				case map[string]interface{}:
					if l, ok := x["list"].([]interface{}); ok {
						items = l
					}
				}
				break
			}
		}
	}
	gs := func(m map[string]interface{}, keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k]; ok && v != nil {
				s := fmt.Sprint(v)
				if s != "" {
					return s
				}
			}
		}
		return ""
	}
	for _, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		pid := gs(m, "project_id", "id", "projectId", "value")
		if pid == "" {
			continue
		}
		name := gs(m, "project_name", "name", "projectName", "label", "title")
		if name == "" {
			name = pid
		}
		out = append(out, map[string]string{"id": pid, "name": name,
			"no": gs(m, "project_no", "no", "code"),
			"project_type": gs(m, "project_type"), "sow_flag": gs(m, "sow_flag")})
	}
	return out
}

// 构造打卡 payload —— 100% 还原 App attendanceHomepage.vue 的 clockingParameters()
// 四种组合：日常/项目 × 上班/下班；最后统一追加经纬度坐标。
func buildPunchPayload(kind string, c Config) map[string]interface{} {
	d := c.Default
	clockInType := 0
	if kind == "out" {
		clockInType = 1
	}
	p := map[string]interface{}{}

	if d.AttendanceType == 0 { // 日常打卡
		p["clockInLocation"] = d.LocationText
		p["clockInType"] = clockInType
		p["attendanceType"] = 0
		p["clockInGroup"] = d.ClockInGroup
		if clockInType == 1 {
			p["jobContent"] = d.JobContent
		}
	} else { // 项目打卡
		p["projectId"] = d.ProjectID
		p["projectType"] = d.ProjectType
		p["clockInGroup"] = d.ClockInGroup
		p["clockInLocation"] = d.LocationText
		p["clockInType"] = clockInType
		p["attendanceType"] = 1
		p["sowFlag"] = d.SowFlag
		p["taskId"] = d.TaskID
		if clockInType == 1 { // 下班
			p["jobContent"] = d.JobContent
			if d.Deliverables != "" {
				p["deliverables"] = d.Deliverables
			} else {
				p["deliverables"] = ""
			}
			// App: ""===status ? "" : status+"%"
			ds := d.DeliverablesStatus
			if ds == "" {
				p["deliverablesStatus"] = ""
			} else if !strings.HasSuffix(ds, "%") {
				p["deliverablesStatus"] = ds + "%"
			} else {
				p["deliverablesStatus"] = ds
			}
			// App: projectErpTaskList = budgetList(每项 ratio/100)，工具无预算列表用空数组
			p["projectErpTaskList"] = []interface{}{}
		}
	}
	// 最后统一追加坐标（clockingParameters 末尾）
	p["latitude"] = d.Latitude
	p["longitude"] = d.Longitude
	return p
}

// ---------- API handlers ----------
func handleSendCode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phone string `json:"phone"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.Phone == "" {
		apiErr(w, "请输入手机号")
		return
	}
	resp, err := smbRequest("/user/api/login/sendLoginCode", "POST",
		map[string]interface{}{"phone": req.Phone}, nil, "")
	if err != nil {
		apiErr(w, err.Error())
		return
	}
	writeJSON(w, map[string]interface{}{"ok": resp.Code == 1, "code": resp.Code,
		"message": resp.Message, "data": resp.Payload})
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	var req struct {
		Username string `json:"username"`
		Code     string `json:"code"`
		CID      string `json:"cid"`
		UUID     string `json:"uuid"`
	}
	b, _ := json.Marshal(body)
	json.Unmarshal(b, &req)
	params := map[string]interface{}{"username": req.Username, "verCode": req.Code}
	if req.CID != "" {
		params["cid"] = req.CID
	}
	if req.UUID != "" {
		params["uuid"] = req.UUID
	}
	resp, err := smbRequest("/user/api/login/loginUser", "POST", params, nil, "")
	if err != nil {
		apiErr(w, err.Error())
		return
	}
	if resp.Code != 1 {
		writeJSON(w, map[string]interface{}{"ok": false, "code": resp.Code, "message": resp.Message})
		return
	}
	info := extractUserinfo(resp.Payload)
	if info == nil {
		writeJSON(w, map[string]interface{}{"ok": false, "code": resp.Code,
			"message": "返回中未找到 bwToken"})
		return
	}
	a := getAccount(id)
	if a == nil {
		apiErr(w, "账号不存在")
		return
	}
	c := a.Config
	applyUserinfoTo(&c, info)
	persistAccountConfig(a.ID, c)
	// 自动更新账号标签为姓名
	if c.User.Name != "" {
		setAccountLabel(a.ID, c.User.Name)
	}
	writeJSON(w, map[string]interface{}{"ok": true, "user": c.User, "id": a.ID})
}

func handleManualToken(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	token, _ := body["token"].(string)
	if token == "" {
		apiErr(w, "请输入 token")
		return
	}
	a := getAccount(id)
	if a == nil {
		apiErr(w, "账号不存在")
		return
	}
	c := a.Config
	c.Token = token
	persistAccountConfig(a.ID, c)
	writeJSON(w, map[string]interface{}{"ok": true})
}

func handleRefreshAccount(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	a := getAccount(id)
	if a == nil || a.Config.Token == "" {
		apiErr(w, "当前没有 token")
		return
	}
	c := a.Config
	resp, err := smbRequest("/user/api/login/getLoginInfo", "GET", map[string]interface{}{}, nil, c.Token)
	if err != nil {
		apiErr(w, err.Error())
		return
	}
	if resp.Code == 1 {
		if info, ok := resp.Payload.(map[string]interface{}); ok {
			applyUserFieldsTo(&c, info)
			persistAccountConfig(a.ID, c)
		}
	}
	writeJSON(w, map[string]interface{}{"ok": resp.Code == 1, "code": resp.Code,
		"message": resp.Message, "user": c.User})
}

// 验证单个账号 token 是否有效（不改配置）
func verifyOne(id string) map[string]interface{} {
	a := getAccount(id)
	if a == nil {
		return map[string]interface{}{"id": id, "valid": false, "code": -1, "message": "账号不存在"}
	}
	if a.Config.Token == "" {
		return map[string]interface{}{"id": a.ID, "label": accountLabel(a.ID), "valid": false, "code": -2, "message": "未登录(无token)"}
	}
	resp, err := smbRequest("/user/api/login/getLoginInfo", "GET", map[string]interface{}{}, nil, a.Config.Token)
	if err != nil {
		return map[string]interface{}{"id": a.ID, "label": accountLabel(a.ID), "valid": false, "code": -3, "message": "请求失败: " + err.Error()}
	}
	msg := resp.Message
	if resp.Code != 1 && msg == "" {
		switch resp.Code {
		case 9005:
			msg = "未登录/token失效"
		case 9002:
			msg = "无权限"
		default:
			msg = "token可能已失效"
		}
	}
	// 同步守护发现的失效标记
	if resp.Code == 1 {
		clearTokenInvalid(a.ID)
	} else if resp.Code == 9005 {
		markTokenInvalid(a.ID, msg)
	}
	// 读取守护的失效标记：成功时上面已清除，失败9005时已标记
	rmsg, rinvalid := getTokenInvalid(a.ID)
	valid := resp.Code == 1 && !rinvalid
	if rinvalid {
		msg = rmsg
	}
	return map[string]interface{}{
		"id": a.ID, "label": accountLabel(a.ID),
		"valid": valid, "code": resp.Code, "message": msg,
	}
}

func handleVerify(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	writeJSON(w, verifyOne(id))
}

func handleVerifyAll(w http.ResponseWriter, r *http.Request) {
	acctMu.Lock()
	ids := []string{}
	for _, a := range store.Accounts {
		ids = append(ids, a.ID)
	}
	acctMu.Unlock()
	results := []map[string]interface{}{}
	for _, id := range ids {
		results = append(results, verifyOne(id))
	}
	writeJSON(w, map[string]interface{}{"ok": true, "results": results})
}

func handleProjects(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	a := getAccount(id)
	if a == nil || a.Config.Token == "" {
		apiErr(w, "请先登录或设置 token")
		return
	}
	resp, err := smbRequest("/hw-central/api/checkWorkV4/projects", "GET",
		map[string]interface{}{}, nil, a.Config.Token)
	if err != nil {
		apiErr(w, err.Error())
		return
	}
	if resp.Code != 1 {
		writeJSON(w, map[string]interface{}{"ok": false, "code": resp.Code,
			"message": resp.Message})
		return
	}
	projects := parseProjects(resp.Payload)
	rememberProjects(projects) // 缓存项目ID→名称，供飞书通知显示项目名
	writeJSON(w, map[string]interface{}{"ok": true, "projects": projects})
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	a := getAccount(id)
	if a == nil || a.Config.Token == "" {
		apiErr(w, "请先登录或设置 token")
		return
	}
	at := a.Config.Default.AttendanceType
	resp, err := smbRequest("/hw-central/api/checkWork/v5/clockInInit", "POST",
		map[string]interface{}{"attendanceType": at}, nil, a.Config.Token)
	if err != nil {
		apiErr(w, err.Error())
		return
	}
	writeJSON(w, map[string]interface{}{"ok": resp.Code == 1, "code": resp.Code,
		"message": resp.Message, "days": resp.Payload})
}

func handlePunch(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	var req struct {
		Kind  string `json:"kind"`
		Live  bool   `json:"live"`
		Force bool   `json:"force"`
	}
	b, _ := json.Marshal(body)
	json.Unmarshal(b, &req)
	a := getAccount(id)
	if a == nil {
		apiErr(w, "账号不存在")
		return
	}
	c := a.Config
	payload := buildPunchPayload(req.Kind, c)
	if !req.Live {
		writeJSON(w, map[string]interface{}{"ok": true, "dry": true, "payload": payload})
		return
	}
	resp, err := smbRequest("/hw-central/api/checkWork/v5/clockIn", "POST", payload, nil, c.Token)
	who := c.User.Name
	if who == "" {
		who = a.Label
	}
	label := "签到(上班)"
	if req.Kind == "out" {
		label = "签退(下班)"
	}
	if err != nil {
		appendPunchLog(a.ID, who, req.Kind, "ERR "+err.Error())
		sendFeishu("❌ 打卡失败（手动·网络）", "账号："+who+"\n"+projectLine(c)+"类型："+label+"\n原因："+err.Error()+"\n时间："+time.Now().Format("2006-01-02 15:04:05"))
		apiErr(w, err.Error())
		return
	}
	if resp.Code == 1 {
		// 写打卡记录 + 同步去重 + 飞书
		appendPunchLog(a.ID, who, req.Kind, "OK")
		day := time.Now().Format("2006-01-02")
		watcher.mu.Lock()
		watcher.done[wkey(a.ID, day, req.Kind)] = true
		watcher.mu.Unlock()
		sendFeishu("✅ 打卡成功（手动）", "账号："+who+"\n"+projectLine(c)+"类型："+label+"\n时间："+time.Now().Format("2006-01-02 15:04:05"))
	} else {
		msg := resp.Message
		if msg == "" {
			if m, ok := resp.Payload.(map[string]interface{}); ok {
				msg = fmt.Sprint(m["message"])
			}
		}
		appendPunchLog(a.ID, who, req.Kind, "FAIL "+fmt.Sprint(resp.Code)+" "+msg)
		sendFeishu("❌ 打卡失败（手动）", "账号："+who+"\n"+projectLine(c)+"类型："+label+"\n原因："+fmt.Sprint(resp.Code)+" "+msg+"\n时间："+time.Now().Format("2006-01-02 15:04:05"))
	}
	writeJSON(w, map[string]interface{}{"ok": resp.Code == 1, "code": resp.Code,
		"message": resp.Message, "data": resp.Payload, "payload": payload})
}

func handleGetConfig(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	a := getAccount(id)
	if a == nil {
		apiErr(w, "账号不存在")
		return
	}
	c := a.Config
	mask := c.Token
	if len(mask) > 8 {
		mask = mask[:8] + "..."
	}
	writeJSON(w, map[string]interface{}{"config": c, "token_mask": mask, "id": a.ID, "has_token": c.Token != ""})
}

func handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	body := readBodyMap(r)
	id := reqID(r, body)
	a := getAccount(id)
	if a == nil {
		apiErr(w, "账号不存在")
		return
	}
	// 从 body 的 default 子对象解析新配置
	var newCfg = a.Config
	if def, ok := body["default"].(map[string]interface{}); ok {
		b, _ := json.Marshal(def)
		json.Unmarshal(b, &newCfg.Default)
	}
	// 保留 token
	if newCfg.Token == "" {
		newCfg.Token = a.Config.Token
	}
	if newCfg.RefreshToken == "" {
		newCfg.RefreshToken = a.Config.RefreshToken
	}
	oldIn, oldOut := a.Config.Default.InTime, a.Config.Default.OutTime
	persistAccountConfig(a.ID, newCfg)
	if oldIn != newCfg.Default.InTime {
		watcher.resetDayFor(a.ID, "in")
	}
	if oldOut != newCfg.Default.OutTime {
		watcher.resetDayFor(a.ID, "out")
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

// ---------- main ----------
func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Start()
}

func main() {
	// 配置文件路径：独立项目，config.json 就在项目根（源码/exe 同级）。
	// 优先 cwd、再 exe 所在目录；两处都没有时在项目根创建默认配置。
	candidates := []string{}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, "config.json"))
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "config.json"))
	}
	configPath = "config.json" // 兜底：当前目录
	found := false
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			configPath = p
			found = true
			break
		}
	}
	if !found {
		// 用 exe 所在目录作为默认配置位置
		if exe, err := os.Executable(); err == nil {
			configPath = filepath.Join(filepath.Dir(exe), "config.json")
		}
	}
	loadAccounts()
	loadDNSCache()   // 加载 DNS IP 缓存（DNS失败兜底）
	restoreRuntime()    // 恢复守护开关和单次任务
	startApproveLoop() // 审批守护独立常驻（不受自动打卡开关影响）
	safeGo("autoVerify", func() { autoVerifyLoop(approveStopCh) }) // token验证独立常驻（按早/晚时间窗随机验证）

	// 认证接口（无需登录）
	http.HandleFunc("/auth/login", handleAuthLogin)
	http.HandleFunc("/auth/logout", handleAuthLogout)
	http.HandleFunc("/auth/password", handleAuthPassword)

	// 静态页面（受保护）
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, indexHTML)
	})
	http.HandleFunc("/api/send-code", handleSendCode)
	http.HandleFunc("/api/login", handleLogin)
	http.HandleFunc("/api/manual-token", handleManualToken)
	http.HandleFunc("/api/refresh-account", handleRefreshAccount)
	http.HandleFunc("/api/verify", handleVerify)
	http.HandleFunc("/api/verify/all", handleVerifyAll)
	http.HandleFunc("/api/projects", handleProjects)
	http.HandleFunc("/api/status", handleStatus)
	http.HandleFunc("/api/punch", handlePunch)
	http.HandleFunc("/api/watch/start", handleWatchStart)
	http.HandleFunc("/api/watch/stop", handleWatchStop)
	http.HandleFunc("/api/watch/status", handleWatchStatus)
	http.HandleFunc("/api/once/start", handleOnceStart)
	http.HandleFunc("/api/once/cancel", handleOnceCancel)
	http.HandleFunc("/api/place/search", handlePlaceSearch)
	http.HandleFunc("/api/history", handleHistory)
	// 多账号管理
	http.HandleFunc("/api/accounts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{"ok": true, "accounts": listAccounts(), "active_id": func() string {
			acctMu.Lock(); defer acctMu.Unlock(); return store.ActiveID
		}()})
	})
	http.HandleFunc("/api/accounts/add", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Label string `json:"label"` }
		json.NewDecoder(r.Body).Decode(&req)
		id := addAccount(req.Label)
		writeJSON(w, map[string]interface{}{"ok": true, "id": id})
	})
	http.HandleFunc("/api/accounts/delete", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID string `json:"id"` }
		json.NewDecoder(r.Body).Decode(&req)
		watcher.resetAccount(req.ID)
		writeJSON(w, map[string]interface{}{"ok": deleteAccount(req.ID)})
	})
	http.HandleFunc("/api/accounts/active", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID string `json:"id"` }
		json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, map[string]interface{}{"ok": setActive(req.ID)})
	})
	http.HandleFunc("/api/accounts/enable", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID      string `json:"id"`
			Enabled bool   `json:"enabled"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, map[string]interface{}{"ok": setAccountEnabled(req.ID, req.Enabled)})
	})
	http.HandleFunc("/api/accounts/label", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, map[string]interface{}{"ok": setAccountLabel(req.ID, req.Label)})
	})
	http.HandleFunc("/api/accounts/approve", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID      string `json:"id"`
			Enabled bool   `json:"enabled"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		ok := setAccountApprove(req.ID, req.Enabled)
		writeJSON(w, map[string]interface{}{"ok": ok})
	})
	http.HandleFunc("/api/approve/status", func(w http.ResponseWriter, r *http.Request) {
		st := approveStatus()
		acctMu.Lock()
		st["enabled"] = store.ApproveEnabled
		acctMu.Unlock()
		writeJSON(w, st)
	})
	http.HandleFunc("/api/approve/enable", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Enabled bool `json:"enabled"` }
		json.NewDecoder(r.Body).Decode(&req)
		acctMu.Lock()
		store.ApproveEnabled = req.Enabled
		saveAccountsLocked()
		acctMu.Unlock()
		writeJSON(w, map[string]interface{}{"ok": true})
	})
	http.HandleFunc("/api/approve/done", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{"ok": true, "records": approveDoneRecords()})
	})
	http.HandleFunc("/api/approve/scan", func(w http.ResponseWriter, r *http.Request) {
		scanApprovals()
		writeJSON(w, map[string]interface{}{"ok": true, "status": approveStatus()})
	})
	// 飞书通知设置
	http.HandleFunc("/api/feishu/get", func(w http.ResponseWriter, r *http.Request) {
		acctMu.Lock()
		wh, sec, notify := store.FeishuWebhook, store.FeishuSecret, store.FeishuNotify
		acctMu.Unlock()
		writeJSON(w, map[string]interface{}{"ok": true, "webhook": wh, "secret": sec, "notify": notify})
	})
	http.HandleFunc("/api/feishu/save", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Webhook string `json:"webhook"`
			Secret  string `json:"secret"`
			Notify  bool   `json:"notify"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		acctMu.Lock()
		store.FeishuWebhook = req.Webhook
		store.FeishuSecret = req.Secret
		store.FeishuNotify = req.Notify
		saveAccountsLocked()
		acctMu.Unlock()
		writeJSON(w, map[string]interface{}{"ok": true})
	})
	http.HandleFunc("/api/feishu/test", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Webhook string `json:"webhook"`
			Secret  string `json:"secret"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Webhook == "" {
			acctMu.Lock()
			req.Webhook, req.Secret = store.FeishuWebhook, store.FeishuSecret
			acctMu.Unlock()
		}
		ok, errMsg := sendFeishuTo(req.Webhook, req.Secret, "🔔 测试消息", "蓝鲸快信自动打卡通知测试\n如果你看到这条消息，说明飞书机器人配置成功。")
		writeJSON(w, map[string]interface{}{"ok": ok, "error": errMsg})
	})
	http.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			handleGetConfig(w, r)
		} else {
			handleSaveConfig(w, r)
		}
	})

	// 监听地址从 config.json 的 listen 字段读取（默认 127.0.0.1:18765）
	listen := store.Listen
	if listen == "" {
		listen = DEFAULT_LISTEN
	}
	// 浏览器打开用本机地址：0.0.0.0 替换为 127.0.0.1
	browserHost := listen
	if strings.HasPrefix(browserHost, "0.0.0.0:") {
		browserHost = "127.0.0.1:" + strings.TrimPrefix(browserHost, "0.0.0.0:")
	} else if strings.HasPrefix(browserHost, ":") {
		browserHost = "127.0.0.1" + browserHost
	}
	url := "http://" + browserHost

	go func() {
		time.Sleep(500 * time.Millisecond)
		openBrowser(url)
	}()

	// GUI 模式无控制台：端口被占用（已有实例）时静默退出
	// 全局认证：除 /auth/login 外所有页面和接口都要求登录
	if err := http.ListenAndServe(listen, globalAuth(http.DefaultServeMux)); err != nil {
		return
	}
}
