# 蓝鲸快信自动打卡工具
Go 实现的多账号自动打卡/审批工具，带本地 Web 管理界面。纯标准库无第三方依赖。

## 功能
- 多账号独立 token/参数/地点，每日自动签到签退(随机延迟)+单次定时打卡
- 自动审批补卡工单(独立总开关，延迟5-20分钟，只通过不拒绝)
- 飞书机器人通知、DNS缓存兜底、网络失败补打、panic防护
- Web访问密码(token 24h有效)、Linux systemd 部署

## 结构
- *.go 后端(单package main) | web/index.html 前端(go:embed嵌入) | config.example.json 模板

## 使用
cp config.example.json config.json  # 改 auth_password
go build -o app . && ./app    # 访问 http://127.0.0.1:18765

## 安全
config.json 含 token/密码/密钥，0600+原子写，已 gitignore，切勿提交。
