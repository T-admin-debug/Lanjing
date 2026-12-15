package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// 百度地图 Web API 公共 ak（来自百度地图 web 端，仅用于地点搜索）
const BAIDU_AK = "E4805d16520de693a3fe707cdc962045"

// BD09MC -> BD09 经纬度（百度墨卡托带 y 轴比例修正）
func bd09mcToBD09(x, y float64) (float64, float64) {
	// 百度有些点返回米级(约1.3e7)，有些是厘米级(约1.3e9)，按量级归一化到米
	if math.Abs(x) > 1e8 {
		x = x / 100.0
		y = y / 100.0
	}
	y = y * 1.0059 // 百度 y 轴投影比例修正（实测，与百度web端对齐）
	lon := x / 20037508.34 * 180
	lat := (2*math.Atan(math.Exp(y*math.Pi/20037508.34)) - math.Pi/2) * 180 / math.Pi
	return lon, lat
}

// BD09MC -> BD09 经纬度（服务端按 BD09 做范围校验，实测 GCJ02 转换会超范围，故直出 BD09）
func bd09mcToGCJ(x, y float64) (float64, float64) {
	return bd09mcToBD09(x, y)
}

type PlaceResult struct {
	Name string  `json:"name"`
	Addr string  `json:"addr"`
	Lat  float64 `json:"lat"`
	Lng  float64 `json:"lng"`
}

// 调百度 qt=s 搜索接口
func handlePlaceSearch(w http.ResponseWriter, r *http.Request) {
	kw := strings.TrimSpace(r.URL.Query().Get("kw"))
	if kw == "" {
		apiErr(w, "请输入关键字")
		return
	}
	city := strings.TrimSpace(r.URL.Query().Get("city"))
	if city == "" {
		city = "315" // 默认南京
	}

	u := "https://api.map.baidu.com/?qt=s&c=" + city +
		"&wd=" + url.QueryEscape(kw) +
		"&rn=10&pn=0&ie=utf-8&oue=1&fromproduct=jsapi&ak=" + BAIDU_AK +
		"&res=api&callback=cb&v=gl"

	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		apiErr(w, err.Error())
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Referer", "https://map.baidu.com/")

	resp, err := httpClient.Do(req)
	if err != nil {
		apiErr(w, err.Error())
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		apiErr(w, err.Error())
		return
	}
	text := string(raw)

	// 去掉 callback 包装： /**/cb && cb({...})
	re := regexp.MustCompile(`(?s)cb\s*&&\s*cb\((.*)\)\s*;?\s*$`)
	m := re.FindStringSubmatch(text)
	body := text
	if len(m) > 1 {
		body = m[1]
	}
	var data map[string]interface{}
	if err := json.Unmarshal([]byte(body), &data); err != nil {
		apiErr(w, "解析搜索结果失败: "+err.Error())
		return
	}

	results := []PlaceResult{}
	seen := map[string]bool{}
	// 递归找所有含 name+x+y 的节点
	var collect func(o interface{}, depth int)
	collect = func(o interface{}, depth int) {
		if depth > 8 {
			return
		}
		switch v := o.(type) {
		case map[string]interface{}:
			xv, xok := v["x"]
			yv, yok := v["y"]
			nm, _ := v["name"].(string)
			if xok && yok && nm != "" {
				x, e1 := toFloat(xv)
				y, e2 := toFloat(yv)
				if e1 == nil && e2 == nil && x > 1e6 && y > 1e6 && !seen[nm] {
					seen[nm] = true
					addr, _ := v["addr"].(string)
					lon, lat := bd09mcToGCJ(x, y)
					results = append(results, PlaceResult{
						Name: nm, Addr: addr,
						Lat: math.Round(lat*1e6) / 1e6,
						Lng: math.Round(lon*1e6) / 1e6,
					})
				}
			}
			for _, val := range v {
				collect(val, depth+1)
			}
		case []interface{}:
			for _, val := range v {
				collect(val, depth+1)
			}
		}
	}
	collect(data, 0)

	writeJSON(w, map[string]interface{}{"ok": true, "results": results})
}

func toFloat(v interface{}) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case string:
		return strconv.ParseFloat(x, 64)
	case json.Number:
		return x.Float64()
	}
	return 0, fmt.Errorf("not a number: %v", v)
}
