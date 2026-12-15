#!/bin/bash
# 蓝鲸快信自动打卡 - 一键控制脚本（systemd）
# 用法: sudo bash control.sh {stop|start|restart|status|log}

SERVICE="lanjing-gui"

case "$1" in
  stop)
    echo "停止服务..."
    systemctl stop "$SERVICE"
    echo "已停止"
    ;;
  start)
    echo "启动服务..."
    systemctl start "$SERVICE"
    echo "已启动"
    ;;
  restart)
    echo "重启服务..."
    systemctl restart "$SERVICE"
    echo "已重启"
    ;;
  status)
    systemctl status "$SERVICE" --no-pager
    ;;
  log)
    journalctl -u "$SERVICE" -f
    ;;
  *)
    echo "蓝鲸快信服务控制"
    echo "用法: sudo bash control.sh {stop|start|restart|status|log}"
    echo ""
    echo "  stop    停止服务"
    echo "  start   启动服务"
    echo "  restart 重启服务"
    echo "  status  查看状态"
    echo "  log     实时日志(Ctrl+C退出)"
    exit 1
    ;;
esac
