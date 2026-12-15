#!/bin/bash
# 蓝鲸快信自动打卡 - Linux systemd 部署脚本
# 用法：把整个 lanjing-go 目录传到服务器，在该目录执行 sudo bash deploy-linux.sh

set -e

APP_DIR="$(cd "$(dirname "$0")" && pwd)"
BIN_NAME="lanjing_gui_linux_amd64"
SERVICE_NAME="lanjing-gui"
SERVICE_FILE="/etc/systemd/system/${SERVICE_NAME}.service"
RUN_USER="$(whoami)"

echo "=== 蓝鲸快信 systemd 部署 ==="
echo "应用目录: $APP_DIR"
echo "运行用户: $RUN_USER"

if [ "$EUID" -ne 0 ]; then
  echo "请用 sudo 运行: sudo bash deploy-linux.sh"
  exit 1
fi

# 赋权
chmod +x "$APP_DIR/$BIN_NAME"

# 写 service 文件
cat > "$SERVICE_FILE" <<EOF
[Unit]
Description=LanJing Auto Check-in Tool
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${RUN_USER}
WorkingDirectory=${APP_DIR}
ExecStart=${APP_DIR}/${BIN_NAME}
Restart=always
RestartSec=10
# 程序自带浏览器打开逻辑，Linux 无桌面时 xdg-open 会静默失败，不影响服务
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

echo "已写入 $SERVICE_FILE"

# 重载 systemd
systemctl daemon-reload
systemctl enable "$SERVICE_NAME"
systemctl restart "$SERVICE_NAME"

sleep 2
echo "=== 服务状态 ==="
systemctl status "$SERVICE_NAME" --no-pager

echo ""
echo "=== 常用命令 ==="
echo "  查看状态: systemctl status $SERVICE_NAME"
echo "  查看日志: journalctl -u $SERVICE_NAME -f"
echo "  重启:     systemctl restart $SERVICE_NAME"
echo "  停止:     systemctl stop $SERVICE_NAME"
echo "  开机自启: systemctl enable $SERVICE_NAME"
echo "  取消自启: systemctl disable $SERVICE_NAME"
echo ""
echo "访问: http://服务器IP:18765"
