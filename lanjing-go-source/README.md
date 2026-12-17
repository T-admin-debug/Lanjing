# Lanjing自动打卡工具
Go 多账号自动打卡/审批工具，本地 Web 界面，纯标准库无第三方依赖。

功能：多账号独立token/参数/地点、每日自动签到签退(随机延迟)+单次任务、
自动审批补卡工单(独立开关，延迟5-20分钟，只通过不拒绝)、
账号token自动验证(每日9:00-11:00与20:00-22:00各随机时刻一次，独立常驻)、
飞书通知(打卡含项目名，项目名存config的project_name)、DNS缓存兜底、
网络失败补打、panic防护、Web密码(24h token)、Linux systemd部署。

结构：*.go后端 | web/index.html前端(go:embed) | config.example.json模板
使用：cp config.example.json config.json (改auth_password)
      go build -o app . && ./app  -> http://127.0.0.1:18765
安全：config.json含token/密码/密钥，0600+原子写，已gitignore，勿提交。
