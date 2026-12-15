package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

const DEFAULT_LISTEN = "0.0.0.0:18765"

// Account 一个账号的完整配置
type Account struct {
	ID             string   `json:"id"`
	Label          string   `json:"label"`          // 显示名（可自定义）
	Enabled        bool     `json:"enabled"`        // 是否参与自动打卡
	ApproveEnabled bool     `json:"approve_enabled"` // 是否参与自动审批
	Config         Config   `json:"config"`         // 该账号的 token/user/default
}

// AccountsConfig 多账号配置（config.json 的新结构）
type AccountsConfig struct {
	Version     int       `json:"version"`
	ActiveID    string    `json:"active_id"`
	Listen      string    `json:"listen"`       // HTTP 监听地址，默认 0.0.0.0:18765
	FeishuWebhook string  `json:"feishu_webhook"` // 飞书机器人 webhook，空则不发送
	FeishuSecret  string  `json:"feishu_secret"`  // 飞书签名密钥（开启了签名校验时填）
	FeishuNotify bool      `json:"feishu_notify"`  // 是否开启飞书提醒
	AuthPassword    string   `json:"auth_password"`     // Web 访问密码（空=默认 admin）
	ApproveEnabled  bool     `json:"approve_enabled"`   // 自动审批总开关
	Accounts        []Account `json:"accounts"`
	// 兼容：保留顶级字段(单账号视图)，由 ActiveID 对应账号同步
}

var acctMu sync.Mutex
var store AccountsConfig

// 从旧单账号 Config 迁移
func migrateFromLegacy(cfg Config) AccountsConfig {
	id := "acc_1"
	a := Account{
		ID: id, Label: cfg.User.Name,
		Enabled: true, Config: cfg,
	}
	if a.Label == "" {
		a.Label = cfg.User.Phone
	}
	if a.Label == "" {
		a.Label = "账号1"
	}
	return AccountsConfig{Version: 2, ActiveID: id, Listen: DEFAULT_LISTEN, FeishuNotify: true, ApproveEnabled: true, Accounts: []Account{a}}
}

// 加载多账号配置：兼容旧格式
func loadAccounts() {
	data, err := os.ReadFile(configPath)
	if err != nil {
		store = migrateFromLegacy(defaultConfig())
		saveAccounts()
		return
	}
	var ac AccountsConfig
	if err := json.Unmarshal(data, &ac); err == nil && len(ac.Accounts) > 0 {
		// 新格式
		store = ac
		// 确保 enabled 至少合理（缺省 true）
		for i := range store.Accounts {
			if store.Accounts[i].ID == "" {
				store.Accounts[i].ID = fmt.Sprintf("acc_%d", i+1)
			}
		}
		if store.ActiveID == "" {
			store.ActiveID = store.Accounts[0].ID
		}
		if store.Listen == "" {
			store.Listen = DEFAULT_LISTEN
			saveAccounts() // loadAccounts 未持锁，用自带锁的版本
		}
		return
	}
	// 旧格式：当作单个 Config
	var legacy Config
	if err := json.Unmarshal(data, &legacy); err == nil {
		store = migrateFromLegacy(legacy)
		saveAccounts()
		return
	}
	store = migrateFromLegacy(defaultConfig())
	saveAccounts()
}

func saveAccounts() error {
	acctMu.Lock()
	defer acctMu.Unlock()
	return saveAccountsLocked()
}

// saveAccountsLocked 调用方必须已持有 acctMu
// 原子写入 + 0600 权限：config.json 含 token/密码，防止其他用户读取和写一半损坏
func saveAccountsLocked() error {
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(configPath, data)
}

// 按 id 找账号，id 为空用 ActiveID。返回副本，避免锁外并发删账号时指针悬空/串号。
func getAccount(id string) *Account {
	acctMu.Lock()
	defer acctMu.Unlock()
	if id == "" {
		id = store.ActiveID
	}
	for i := range store.Accounts {
		if store.Accounts[i].ID == id {
			cp := store.Accounts[i] // Config 是值类型，整体拷贝
			return &cp
		}
	}
	if len(store.Accounts) > 0 {
		cp := store.Accounts[0]
		return &cp
	}
	return nil
}

// 列出所有账号（摘要，不含 token 明文）
func listAccounts() []map[string]interface{} {
	acctMu.Lock()
	defer acctMu.Unlock()
	out := []map[string]interface{}{}
	for _, a := range store.Accounts {
		mask := ""
		if len(a.Config.Token) > 8 {
			mask = a.Config.Token[:8] + "..."
		} else if a.Config.Token != "" {
			mask = "***"
		}
		out = append(out, map[string]interface{}{
			"id": a.ID, "label": a.Label, "enabled": a.Enabled,
			"approve_enabled": a.ApproveEnabled,
			"active": a.ID == store.ActiveID,
			"name": a.Config.User.Name, "phone": a.Config.User.Phone,
			"token_mask": mask,
			"in_time": a.Config.Default.InTime, "out_time": a.Config.Default.OutTime,
			"location": a.Config.Default.LocationText,
		})
	}
	return out
}

// 新建账号（空配置，从默认模板），返回新账号 ID
func addAccount(label string) string {
	acctMu.Lock()
	defer acctMu.Unlock()
	// 用现有最大编号+1，避免删除账号后 ID 复用导致旧 runtime 记录串号
	maxID := 0
	for _, a := range store.Accounts {
		var n int
		if _, e := fmt.Sscanf(a.ID, "acc_%d", &n); e == nil && n > maxID {
			maxID = n
		}
	}
	id := fmt.Sprintf("acc_%d", maxID+1)
	if label == "" {
		label = "账号" + fmt.Sprintf("%d", len(store.Accounts)+1)
	}
	a := Account{ID: id, Label: label, Enabled: true, Config: defaultConfig()}
	store.Accounts = append(store.Accounts, a)
	saveAccountsLocked()
	return id
}

// 删除账号
func deleteAccount(id string) bool {
	acctMu.Lock()
	defer acctMu.Unlock()
	for i, a := range store.Accounts {
		if a.ID == id {
			store.Accounts = append(store.Accounts[:i], store.Accounts[i+1:]...)
			if store.ActiveID == id && len(store.Accounts) > 0 {
				store.ActiveID = store.Accounts[0].ID
			}
			saveAccountsLocked()
			return true
		}
	}
	return false
}

// 设置当前账号
func setActive(id string) bool {
	acctMu.Lock()
	defer acctMu.Unlock()
	for _, a := range store.Accounts {
		if a.ID == id {
			store.ActiveID = id
			saveAccountsLocked()
			return true
		}
	}
	return false
}

// 更新账号的 enabled
func setAccountEnabled(id string, enabled bool) bool {
	acctMu.Lock()
	defer acctMu.Unlock()
	for i := range store.Accounts {
		if store.Accounts[i].ID == id {
			store.Accounts[i].Enabled = enabled
			saveAccountsLocked()
			return true
		}
	}
	return false
}

func setAccountApprove(id string, enabled bool) bool {
	acctMu.Lock()
	defer acctMu.Unlock()
	for i := range store.Accounts {
		if store.Accounts[i].ID == id {
			store.Accounts[i].ApproveEnabled = enabled
			saveAccountsLocked()
			return true
		}
	}
	return false
}

// 更新账号 label
func setAccountLabel(id, label string) bool {
	acctMu.Lock()
	defer acctMu.Unlock()
	for i := range store.Accounts {
		if store.Accounts[i].ID == id {
			store.Accounts[i].Label = label
			saveAccountsLocked()
			return true
		}
	}
	return false
}

// 保存某账号的 Config 回 store（在持锁状态下由调用方修改后调用）
func persistAccountConfig(id string, c Config) {
	acctMu.Lock()
	defer acctMu.Unlock()
	for i := range store.Accounts {
		if store.Accounts[i].ID == id {
			store.Accounts[i].Config = c
			saveAccountsLocked()
			return
		}
	}
}

// atomicWriteFile 原子写入（临时文件+Rename）+ 0600 权限，防写一半损坏、防其他用户读取
func atomicWriteFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
