# 连接成功后、Shell 打开前执行，可随意修改；清空并保存即可关闭。
g='\033[38;2;141;229;191m' n='\033[0m'

printf "$g"
cat <<'LOGO'
  .----------------.
  |  __            |
  |  \ \           |
  |   \ \          |
  |   / /   _____  |
  |  /_/   |_____| |
  '----------------'
LOGO
printf "$n\n"

row() { printf "  $g%s$n  %s\n" "$1" "$2"; }

# 读取两次 /proc/stat，计算这段时间内的 CPU 占用
cpu() { awk '/^cpu /{print $2+$3+$4+$7+$8+$9, $5+$6}' /proc/stat; }
read -r busy1 idle1 < <(cpu)
sleep 0.2
read -r busy2 idle2 < <(cpu)
used=$((busy2 - busy1)) total=$((busy2 - busy1 + idle2 - idle1))
((total > 0)) || total=1

system=$(. /etc/os-release 2>/dev/null; echo "${PRETTY_NAME:-Linux}")
# 略过 Docker 和虚拟机使用的网卡
ips=$(ip -o -4 addr show scope global 2>/dev/null |
  awk '$2 !~ /^(docker|br-|veth|virbr)/ {sub(/\/.*/, "", $4); printf "%s%s", s, $4; s=", "}')
memory=$(awk '/^MemTotal:/{t=$2} /^MemAvailable:/{a=$2}
  END {printf "%.1f / %.1f GiB (%d%%)", (t-a)/1048576, t/1048576, (t-a)*100/t}' /proc/meminfo)
boot=$(date -d "@$(awk '/^btime/{print $2}' /proc/stat)" '+%Y-%m-%d %H:%M')
up=$(awk '{m=int($1/60); printf "%d 天 %d 小时 %d 分", m/1440, m%1440/60, m%60}' /proc/uptime)

row '主机名称' "$(uname -n)"
row '系统版本' "$system"
row 'IP 地址 ' "${ips:-未知}"
row 'CPU 占用' "$((used * 100 / total))% ($(nproc) 核)"
row '系统负载' "$(cut -d' ' -f1-3 /proc/loadavg)"
row '内存占用' "$memory"
row '启动时间' "$boot"
row '运行时长' "$up"
echo
