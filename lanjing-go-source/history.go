package main

import (
	"bufio"
	"net/http"
	"os"
	"sort"
	"strings"
)

type PunchRecord struct {
	Time      string `json:"time"`
	AccountID string `json:"account_id"`
	Who       string `json:"who"`
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	Status    string `json:"status"` // OK / FAIL / ERR
}

// 读取打卡历史（punch.log），支持新格式和旧格式
func handleHistory(w http.ResponseWriter, r *http.Request) {
	records := []PunchRecord{}
	f, err := os.Open(punchLogPath())
	if err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			parts := strings.Split(line, "|")
			if len(parts) >= 5 {
				// 新格式: 时间 | accountID | 姓名 | in/out | 状态
				kind := strings.TrimSpace(parts[3])
				status := strings.TrimSpace(parts[4])
				label := "签到"
				if kind == "out" {
					label = "签退"
				}
				records = append(records, PunchRecord{
					Time: strings.TrimSpace(parts[0]),
					AccountID: strings.TrimSpace(parts[1]),
					Who: strings.TrimSpace(parts[2]),
					Kind: kind, Label: label, Status: status,
				})
			} else {
				// 旧格式: 时间 accountID 姓名 kind OK（空格分隔）
				fields := strings.Fields(line)
				if len(fields) >= 4 && fields[len(fields)-1] == "OK" {
					kind := fields[len(fields)-2]
					label := "签到"
					if kind == "out" {
						label = "签退"
					}
					who := ""
					if len(fields) >= 3 {
						who = fields[2]
					}
					records = append(records, PunchRecord{
						Time: fields[0] + " " + fields[1],
						AccountID: fields[1], Who: who, Kind: kind, Label: label, Status: "OK",
					})
				}
			}
		}
	}
	// 按时间倒序（最新在前）
	sort.Slice(records, func(i, j int) bool { return records[i].Time > records[j].Time })
	// 最多返回 500 条
	if len(records) > 500 {
		records = records[:500]
	}
	writeJSON(w, map[string]interface{}{"ok": true, "records": records})
}
