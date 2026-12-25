#!/usr/bin/env bash

cat > /etc/systemd/system/critest.service << EOF
[Unit]
Description=critest script
[Service]
Type=simple
Environment="IS_SYSTEMD_CGROUP=true"
Environment="SANDBOXER=${SANDBOXER:-}"
RemainAfterExit=yes
# containerd and its shims run in this unit. The default TasksMax is 15% of
# the pids.max of the container, which is too small for critest.
TasksMax=infinity
ExecStart=/bin/bash /docker-entrypoint.sh
StandardOutput=/dev/stdout
StandardError=/dev/stderr
[Install]
WantedBy=default.target
EOF


function echo_exit_code() {
    echo "${1:-1}" > /tmp/critest_exit_code.txt
    /bin/systemctl poweroff
}

function start(){
  systemctl enable critest.service
  journalctl -f &
  exec /lib/systemd/systemd
}

case $1 in
    start)
      start
      ;;
    exit)
      echo_exit_code "$2"
      ;;
esac
