#!/usr/bin/env bash
# Compact Slurm monitoring for any project on a Slurm cluster.
#
#   slurm              dashboard: running, queued, failures today
#   slurm q            queue, one line per job
#   slurm h [n]        recent jobs today (default 15)
#   slurm l [id]       follow the log of a job or array task
#   slurm w [sec]      live dashboard (default 5 s)
#   slurm why <id>     why a job is pending
#   slurm ps [id]      per-task CPU cores and memory of running jobs
#   slurm io <id>      live memory, disk I/O, log growth
#   slurm eta <id>     progress and ETA from [n/N] in the log
#   slurm k <id>       cancel a job
#
# Array logs: `slurm l 153211_7` follows task 7. `slurm l 153211`
# follows the newest matching task log.
set -uo pipefail

if ((BASH_VERSINFO[0] < 4)); then
    echo "slurm: bash 4 or newer is required (found ${BASH_VERSION})" >&2
    exit 1
fi

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
SELF="$SCRIPT_DIR/$(basename -- "${BASH_SOURCE[0]}")"
REPO=$(dirname -- "$SCRIPT_DIR")
CONFIG_FILE=${SLURM_STATUS_CONFIG:-${XDG_CONFIG_HOME:-$HOME/.config}/slurm-status/config}

config_value() {  # key -> value from the config file
    local key=$1 value
    [[ -r $CONFIG_FILE ]] || return 1
    value=$(sed -n "s/^[[:space:]]*${key}[[:space:]]*=[[:space:]]*//p" "$CONFIG_FILE" | tail -n1)
    value=${value%\"}
    value=${value#\"}
    [[ -n $value ]] || return 1
    printf '%s' "${value/#\~/$HOME}"
}

log_dirs() {  # newline-separated existing log directories
    local raw dir expanded
    raw=${SLURM_LOG_DIRS:-$(config_value LOG_DIRS || true)}
    if [[ -z $raw ]]; then
        raw="$PWD/logs:$PWD/output/logs:$PWD/cluster/slurm/logs"
        raw+=":$REPO/output/logs/*:$REPO/output/logs:$REPO/cluster/slurm/logs"
    fi
    (
        local IFS=:
        for dir in $raw; do
            dir=${dir/#\~/$HOME}
            for expanded in $dir; do
                [[ -d $expanded ]] && printf '%s\n' "$expanded"
            done
        done
    ) | awk '!seen[$0]++'
}

if { [ -t 1 ] || [ -n "${SLURM_WATCH:-}" ]; } && [ -z "${NO_COLOR:-}" ]; then
    CR=$'\033[31m' CG=$'\033[32m' CY=$'\033[33m' CD=$'\033[2m' C0=$'\033[0m'
else
    CR='' CG='' CY='' CD='' C0=''
fi

die() { echo "slurm: $*" >&2; exit 1; }

trim() {
    local s=$1
    s=${s%%$'\n'*}
    s=${s%"${s##*[![:space:]]}"}
    printf '%s' "$s"
}

hbytes() {  # KiB -> human readable
    local k=${1:-0}
    if ((k >= 1073741824)); then
        printf '%d.%dT' $((k / 1073741824)) $(((k % 1073741824) * 10 / 1073741824))
    elif ((k >= 1048576)); then
        printf '%d.%dG' $((k / 1048576)) $(((k % 1048576) * 10 / 1048576))
    elif ((k >= 1024)); then
        printf '%dM' $((k / 1024))
    elif ((k > 0)); then
        printf '%dK' "$k"
    fi
}

reqmem() {  # "8Gn" -> "8G"
    local m=${1:-}
    printf '%s' "${m%[nc]}"
}

range_size() {  # "1-47%47" -> 47
    local spec=${1:-} part a b n=0
    spec=${spec%%%*}
    local -a parts
    IFS=, read -r -a parts <<<"$spec"
    for part in "${parts[@]}"; do
        if [[ $part == *-* ]]; then
            a=${part%-*}
            b=${part#*-}
            n=$((n + b - a + 1))
        else
            [[ -n $part ]] && n=$((n + 1))
        fi
    done
    printf '%d' "$n"
}

array_info() {  # jobid -> "1-47%47" (empty if the range is not visible)
    scontrol show job "$1" 2>/dev/null |
        tr ' ' '\n' |
        sed -n 's/^ArrayTaskId=//p' |
        grep -E '[-%,]' |
        head -n1
}

dep_target() {  # jobid -> dependency token, e.g. 153204 or 153211_*
    scontrol show job "$1" 2>/dev/null |
        tr ' ' '\n' |
        sed -n 's/^Dependency=[a-z]*:\([0-9_*]*\).*/\1/p' |
        head -n1
}

array_done() {  # jobid -> number of COMPLETED tasks
    sacct -j "$1" -X -n -P --format=JobID,State 2>/dev/null |
        awk -F'|' -v b="$1" '$1 ~ "^" b "_[0-9]+$" && $2 ~ /^COMPLETED/ {n++} END {print n+0}'
}

progress() {  # done total -> "[####....] done/total"
    local done=$1 total=$2 width=8 fill=0 i out=''
    ((total > 0)) && fill=$((done * width / total))
    for ((i = 0; i < width; i++)); do
        ((i < fill)) && out+='#' || out+='.'
    done
    printf '[%s] %d/%d' "$out" "$done" "$total"
}

cmd_dashboard() {
    local now rows line base range id name state elapsed left mem cpus reason node
    local key total done_n usage bar label dep cpu c memval mark exitcode
    local -a order=() running=() queued=() fails=() acct_rows=()
    local run_n=0 pend_n=0 fail_n=0 run_cpus=0 run_mem=0

    now=$(date +%H:%M)
    mapfile -t rows < <(squeue --me -h -t R,PD -o "%i|%j|%T|%M|%L|%m|%C|%r|%R|%P" 2>/dev/null)

    declare -A g_name g_left g_mem g_reason g_node g_total g_run g_first g_arr g_range g_part g_elapsed g_cpus
    for line in "${rows[@]}"; do
        IFS='|' read -r id name state elapsed left mem cpus reason node part <<<"$line"
        key=${id%%_*}
        if [[ -z ${g_name[$key]:-} ]]; then
            order+=("$key")
            g_name[$key]=$name
            g_left[$key]=$left
            g_mem[$key]=$mem
            g_reason[$key]=$reason
            g_node[$key]=$node
            g_part[$key]=$part
            g_total[$key]=0
            g_run[$key]=0
            g_arr[$key]=0
            g_range[$key]=''
        fi
        [[ $id == *_* ]] && g_arr[$key]=1
        g_total[$key]=$((g_total[$key] + 1))
        if [[ $state == RUNNING ]]; then
            g_run[$key]=$((g_run[$key] + 1))
            run_n=$((run_n + 1))
            if [[ $cpus =~ ^[0-9]+$ ]]; then
                run_cpus=$((run_cpus + cpus))
            fi
            run_mem=$((run_mem + $(mem_kib "$(reqmem "$mem")")))
            if [[ -z ${g_first[$key]:-} ]]; then
                g_first[$key]=$id
                g_elapsed[$key]=$elapsed
                g_cpus[$key]=$cpus
            fi
        else
            local n_pend=1 r=''
            if [[ $id == *"["* ]]; then
                r=${id#*[}
                r=${r%%]*}
                r=${r%%%*}
                n_pend=$(range_size "$r")
            fi
            pend_n=$((pend_n + n_pend))
        fi
    done

    for key in "${order[@]}"; do
        if ((g_arr[$key])); then
            g_range[$key]=$(array_info "$key")
            total=$(range_size "${g_range[$key]}")
            ((total > 0)) && g_total[$key]=$total
        fi
        if ((g_run[$key] > 0)); then running+=("$key"); else queued+=("$key"); fi
    done

    printf '%sSLURM%s  %s  ·  %d running  %d queued' "$CD" "$C0" "$now" "$run_n" "$pend_n"

    local done_n_total=0
    local -a cancels=()
    mapfile -t acct_rows < <(sacct -S today -X -n -P --format=JobID,JobName,State,Elapsed,ExitCode 2>/dev/null)
    for line in "${acct_rows[@]}"; do
        IFS='|' read -r id name state elapsed exitcode <<<"$line"
        case $state in
            COMPLETED*)
                done_n_total=$((done_n_total + 1))
                ;;
            CANCELLED*)
                [[ $id != *_* ]] && cancels+=("$line")
                ;;
            FAILED* | TIMEOUT* | OUT_OF_MEMORY* | NODE_FAIL* | BOOT_FAIL* | DEADLINE*)
                fails+=("$line")
                ;;
        esac
    done
    fail_n=${#fails[@]}
    local cancel_n=${#cancels[@]}
    ((done_n_total > 0)) && printf '  ·  %d done' "$done_n_total"
    ((fail_n > 0)) && printf '  ·  %s%d failed%s' "$CR" "$fail_n" "$C0"
    ((cancel_n > 0)) && printf '  ·  %s%d cancelled%s' "$CY" "$cancel_n" "$C0"
    printf '\n'
    fs_line
    if ((run_n > 0)); then
        printf '%sREQ%s  %d tasks · %d cpus · %s RAM reserved\n' \
            "$CD" "$C0" "$run_n" "$run_cpus" "$(hbytes "$run_mem")"
    fi

    if ((${#running[@]})); then
        printf '\n%sRUNNING%s\n' "$CD" "$C0"
        printf '  %-8s %-15s %-10s %8s %8s  %-9s %-6s %s\n' JOBID NAME PARTITION ELAPSED LEFT MEM CPU DETAIL
        for key in "${running[@]}"; do
            left=${g_left[$key]}
            mem=$(reqmem "${g_mem[$key]}")
            mark='  '
            [[ -n ${SLURM_SELECTED:-} && $key == "$SLURM_SELECTED" ]] && mark="${CY}>${C0} "
            IFS='|' read -r usage cpu < <(
                job_usage "${g_first[$key]}" "${g_elapsed[$key]:-0}" "${g_cpus[$key]:-1}"
            )
            memval="${usage:-?}/$mem"
            c=$C0
            if [[ -n $cpu ]]; then
                case $(awk -v v="${cpu%%/*}" 'BEGIN { print (v < 0.05 ? "r" : (v < 0.4 ? "y" : "g")) }') in
                    r) c=$CR ;;
                    y) c=$CY ;;
                    g) c=$CG ;;
                esac
            fi
            if ((g_total[$key] > 1)); then
                done_n=$(array_done "$key")
                ((g_total[$key] < done_n + g_run[$key])) && g_total[$key]=$((done_n + g_run[$key]))
                bar=$(progress "$done_n" "${g_total[$key]}")
                label=${g_name[$key]}
                [[ -n ${g_range[$key]} ]] && label+="[${g_range[$key]%%%*}]"
                printf '%s%-8s %-15s %-10s %8s %8s  %-9s %s%-6s%s %s%s · %d run%s\n' \
                    "$mark" "$key" "${label:0:15}" "${g_part[$key]}" "${g_elapsed[$key]}" "$left" "$memval" \
                    "$c" "$cpu" "$C0" "$CG" "$bar" "${g_run[$key]}" "$C0"
            else
                printf '%s%-8s %-15s %-10s %8s %8s  %-9s %s%-6s%s %s\n' \
                    "$mark" "$key" "${g_name[$key]:0:15}" "${g_part[$key]}" "${g_elapsed[$key]}" "$left" "$memval" \
                    "$c" "$cpu" "$C0" "${g_node[$key]}"
            fi
        done
    fi

    if ((${#queued[@]})); then
        printf '\n%sQUEUED%s\n' "$CD" "$C0"
        printf '  %-8s %-18s %-9s %8s  %s\n' JOBID NAME PARTITION MEM WAITING
        for key in "${queued[@]}"; do
            label=${g_name[$key]}
            ((g_total[$key] > 1)) && [[ -n ${g_range[$key]} ]] && label+="[${g_range[$key]%%%*}]"
            dep=$(dep_target "$key")
            if [[ -n $dep ]]; then
                reason="after ${dep%_\*}"
                [[ $dep == *_* ]] && reason+=" (all tasks)"
            else
                reason=${g_reason[$key]}
            fi
            mark='  '
            [[ -n ${SLURM_SELECTED:-} && $key == "$SLURM_SELECTED" ]] && mark="${CY}>${C0} "
            printf '%s%-8s %-18s %-9s %8s  %s\n' \
                "$mark" "$key" "${label:0:18}" "${g_part[$key]}" "$(reqmem "${g_mem[$key]}")" "$reason"
        done
    fi

    if ((fail_n > 0)); then
        local fail_show=${FAIL_SHOW:-5} fail_start=0 fail_i
        [[ $fail_show =~ ^[0-9]+$ ]] || fail_show=5
        printf '\n%sFAILED TODAY (%d)%s\n' "$CD" "$fail_n" "$C0"
        ((fail_n > fail_show)) && fail_start=$((fail_n - fail_show))
        for ((fail_i = fail_start; fail_i < fail_n; fail_i++)); do
            line=${fails[$fail_i]}
            IFS='|' read -r id name state elapsed exitcode <<<"$line"
            mark='  '
            [[ -n ${SLURM_SELECTED:-} && $id == "$SLURM_SELECTED" ]] && mark="${CY}>${C0} "
            printf '%s%-10s %-18s %s%-10s%s %-9s exit %s\n' \
                "$mark" "$id" "${name:0:18}" "$CR" "${state%% *}" "$C0" "$elapsed" "${exitcode:-?}"
        done
        ((fail_n > fail_show)) && printf '  %s... %d more: slurm h%s\n' "$CD" "$((fail_n - fail_show))" "$C0"
    fi

    if [[ -n ${SLURM_WATCH:-} ]]; then
        if [[ ${SLURM_PAUSED:-0} == 1 ]]; then
            printf '\n%s q quit  r refresh  p resume  j/k move  l log  i io  y why  %sPAUSED%s\n' "$CD" "$CY" "$C0"
        else
            printf '\n%s q quit  r refresh  p pause  j/k move  l log  i io  y why %s\n' "$CD" "$C0"
        fi
    else
        printf '\n%s slurm l  follow log   slurm w  watch   slurm h  history %s\n' "$CD" "$C0"
    fi
}

cmd_keys() {  # ordered job keys matching dashboard rows: running, queued, failed
    local line id name state elapsed exitcode key fail_show fail_start fail_i
    local -a order=() running=() queued=() fails=() rows=()
    local -A seen=() grun=()
    mapfile -t rows < <(squeue --me -h -t R,PD -o "%i|%T" 2>/dev/null)
    for line in "${rows[@]}"; do
        IFS='|' read -r id state <<<"$line"
        key=${id%%_*}
        if [[ -z ${seen[$key]:-} ]]; then
            seen[$key]=1
            order+=("$key")
            grun[$key]=0
        fi
        [[ $state == RUNNING ]] && grun[$key]=1
    done
    for key in "${order[@]}"; do
        if ((grun[$key])); then running+=("$key"); else queued+=("$key"); fi
    done
    while IFS='|' read -r id name state elapsed exitcode; do
        case $state in
            FAILED* | TIMEOUT* | OUT_OF_MEMORY* | NODE_FAIL* | BOOT_FAIL* | DEADLINE*)
                fails+=("$id")
                ;;
        esac
    done < <(sacct -S today -X -n -P --format=JobID,JobName,State,Elapsed,ExitCode 2>/dev/null)
    fail_show=${FAIL_SHOW:-5}
    [[ $fail_show =~ ^[0-9]+$ ]] || fail_show=5
    fail_start=0
    ((${#fails[@]} > fail_show)) && fail_start=$((${#fails[@]} - fail_show))
    ((${#running[@]})) && printf '%s\n' "${running[@]}"
    ((${#queued[@]})) && printf '%s\n' "${queued[@]}"
    for ((fail_i = fail_start; fail_i < ${#fails[@]}; fail_i++)); do
        printf '%s\n' "${fails[$fail_i]}"
    done
}

cmd_queue() {
    printf '%-20s %-16s %-9s %-9s %-10s %-10s %-5s %s\n' \
        JOBID NAME STATE PARTITION ELAPSED LEFT MEM NODE/REASON
    squeue --me -h -o "%i|%j|%T|%M|%L|%m|%R|%P" 2>/dev/null |
        while IFS='|' read -r id name state elapsed left mem detail part; do
            [[ $state == PENDING ]] && left='-'
            printf '%-20s %-16s %-9s %-9s %-10s %-10s %-5s %s\n' \
                "${id:0:20}" "${name:0:16}" "$state" "$part" "$elapsed" "$left" \
                "$(reqmem "$mem")" "$(trim "$detail")"
        done
}

cmd_history() {
    local n=${1:-15} id name state elapsed end part
    printf '%-12s %-20s %-9s %-11s %-10s %s\n' JOBID NAME PARTITION STATE ELAPSED END
    sacct -S today -X -n -P --format=JobID,JobName%20,Partition,State,Elapsed,End 2>/dev/null |
        tail -n "$n" | tac |
        while IFS='|' read -r id name part state elapsed end; do
            state=${state%% *}
            if [[ $end == Unknown ]]; then
                end='-'
            else
                end=${end#*T}
                end=${end:0:5}
            fi
            printf '%-12s %-20s %-9s %-11s %-10s %s\n' \
                "${id:0:12}" "${name:0:20}" "${part:0:9}" "$state" "$elapsed" "$end"
        done
}

newest_running_id() {  # newest started task among running jobs
    squeue --me -h -t R -o "%i|%S" 2>/dev/null |
        sort -t'|' -k2 | tail -n1 | cut -d'|' -f1
}

newest_today_id() {  # last job that ended today
    sacct -S today -X -n -P --format=JobID,End 2>/dev/null |
        sort -t'|' -k2 | tail -n1 | cut -d'|' -f1
}

cmd_log() {
    local id=${1:-} f
    if [[ -z $id ]]; then
        id=$(newest_running_id)
        [[ -n $id ]] || id=$(newest_today_id)
        [[ -n $id ]] || die "no running or completed job today"
        printf '%snewest job: %s%s\n' "$CD" "$id" "$C0"
    fi
    f=$(log_path "$id" || true)
    [[ -n $f ]] || die "no log found for $id; set SLURM_LOG_DIRS or LOG_DIRS in $CONFIG_FILE"
    printf '%s%s%s\n' "$CD" "${f##*/}" "$C0"
    exec tail -n 40 -F -- "$f"
}

cmd_watch() {
    local sec=${1:-5} key rc frame i nprev ncur paused=0 wait rows saved=''
    local sel_idx=0 sel_key='' b c f out found
    local -a prev=() cur=() jobs=()
    [[ $sec =~ ^[0-9]+$ ]] || die "usage: slurm w [seconds]"
    rows=$(tput lines 2>/dev/null || echo 24)
    [[ $rows =~ ^[0-9]+$ ]] || rows=24
    printf '\033[?25l'
    if [ -t 0 ] && saved=$(stty -g 2>/dev/null); then
        stty -echo -icanon min 1 time 0
        trap "stty $saved 2>/dev/null; printf '\\033[?25h'" EXIT
    else
        trap 'printf "\033[?25h"' EXIT
    fi
    trap 'exit 130' INT
    trap 'exit 143' TERM
    printf '\033[H\033[2J'
    while :; do
        mapfile -t jobs < <("$SELF" __keys 2>/dev/null)
        if ((${#jobs[@]} == 0)); then
            sel_idx=0
            sel_key=''
        else
            found=0
            if [[ -n $sel_key ]]; then
                for ((i = 0; i < ${#jobs[@]}; i++)); do
                    if [[ ${jobs[i]} == "$sel_key" ]]; then
                        sel_idx=$i
                        found=1
                        break
                    fi
                done
            fi
            if ((!found)); then
                ((sel_idx >= ${#jobs[@]})) && sel_idx=$((${#jobs[@]} - 1))
                ((sel_idx < 0)) && sel_idx=0
                sel_key=${jobs[$sel_idx]}
            fi
        fi
        if ((paused)); then
            frame=$(SLURM_PAUSED=1 SLURM_SELECTED="$sel_key" SLURM_WATCH=1 "$SELF")
        else
            frame=$(SLURM_SELECTED="$sel_key" SLURM_WATCH=1 "$SELF")
        fi
        mapfile -t cur <<<"$frame"
        ncur=${#cur[@]}
        nprev=${#prev[@]}
        if ((ncur >= rows || nprev >= rows)); then
            printf '\033[H\033[2J%s\n' "$frame"
            prev=()
        else
            for ((i = 0; i < ncur || i < nprev; i++)); do
                if ((i >= ncur)); then
                    printf '\033[%d;1H\033[2K' "$((i + 1))"
                elif ((i >= nprev)) || [[ ${cur[i]} != "${prev[i]}" ]]; then
                    printf '\033[%d;1H\033[2K%s' "$((i + 1))" "${cur[i]}"
                fi
            done
            prev=("${cur[@]}")
        fi
        if [ ! -t 0 ]; then
            sleep "$sec"
            continue
        fi
        while :; do
            wait=$sec
            ((paused)) && wait=3600
            key=''
            IFS= read -rsn1 -t "$wait" key
            rc=$?
            ((rc == 0)) || break
            if [[ $key == $'\e' ]]; then
                IFS= read -rsn1 -t 0.05 b
                if [[ $b == '[' ]]; then
                    IFS= read -rsn1 -t 0.05 c
                    case $c in
                        A) key=k ;;
                        B) key=j ;;
                        *) continue ;;
                    esac
                else
                    continue
                fi
            fi
            case $key in
                q | Q) return 0 ;;
                r | R) break ;;
                p | P)
                    paused=$((1 - paused))
                    break
                    ;;
                j | J)
                    if ((${#jobs[@]})); then
                        sel_idx=$(((sel_idx + 1) % ${#jobs[@]}))
                        sel_key=${jobs[$sel_idx]}
                        break
                    fi
                    ;;
                k | K)
                    if ((${#jobs[@]})); then
                        sel_idx=$(((sel_idx - 1 + ${#jobs[@]}) % ${#jobs[@]}))
                        sel_key=${jobs[$sel_idx]}
                        break
                    fi
                    ;;
                l | L | i | I | y | Y)
                    [[ -n $sel_key ]] || continue
                    out=''
                    case $key in
                        l | L)
                            f=$(log_path "$sel_key" 2>/dev/null || true)
                            if [[ -n $f && -f $f ]]; then
                                out=$(printf '%s%s%s\n' "$CD" "${f##*/}" "$C0"; tail -n 30 -- "$f")
                            else
                                out="no log found for $sel_key"
                            fi
                            ;;
                        i | I) out=$(cmd_io "$sel_key" 2>&1) ;;
                        y | Y) out=$(cmd_why "$sel_key" 2>&1) ;;
                    esac
                    printf '\033[H\033[2J%s\n' "$out"
                    printf '\n%s press any key to return %s\n' "$CD" "$C0"
                    IFS= read -rsn1 key
                    printf '\033[H\033[2J'
                    prev=()
                    break
                    ;;
            esac
        done
    done
}

cmd_why() {
    local id=${1:-} line name state elapsed limit reason start dep dstate
    [[ -n $id ]] || die "usage: slurm why <jobid>"
    line=$(squeue -h -j "$id" -o "%i|%j|%T|%M|%l|%r|%S|%P" 2>/dev/null | head -n1)
    if [[ -z $line ]]; then
        local jid jname jstate jexit jelapsed jend jpart
        IFS='|' read -r jid jname jstate jexit jelapsed jend jpart < <(
            sacct -j "$id" -X -n -P --format=JobID,JobName,State,ExitCode,Elapsed,End,Partition 2>/dev/null | head -n1
        )
        [[ -n ${jid:-} ]] || die "no job $id"
        printf '%s  %s  %s  partition %s\n' "$jid" "$jname" "${jstate%% *}" "${jpart:-?}"
        printf '  exit     %s\n  elapsed  %s\n  ended    %s\n' "$jexit" "$jelapsed" "${jend#*T}"
        return
    fi
    IFS='|' read -r id name state elapsed limit reason start part <<<"$line"
    printf '%s  %s  %s  partition %s\n' "$id" "$name" "$state" "$part"
    printf '  reason   %s\n' "$reason"
    dep=$(dep_target "$id")
    if [[ -n $dep ]]; then
        local dep_id=${dep%_\*}
        dstate=$(squeue -h -j "$dep_id" -o "%T" 2>/dev/null | head -n1)
        [[ -z $dstate ]] && dstate=$(sacct -j "$dep_id" -X -n -P --format=State 2>/dev/null | head -n1)
        printf '  waits on %s (%s)\n' "$dep" "${dstate:-unknown}"
    fi
    [[ $start != N/A && $start != Unknown ]] && printf '  start    %s\n' "$start"
    printf '  elapsed  %s / %s\n' "$elapsed" "$limit"
}

log_path() {
    local id=${1:-} p='' dir key shown array_id name value
    [[ -n $id ]] || return 1
    for key in StdOut StdErr; do
        value=$(scontrol show job "$id" 2>/dev/null | tr ' ' '\n' | sed -n "s/^${key}=//p" | head -n1)
        if [[ -n $value && -f $value ]]; then
            printf '%s' "$value"
            return 0
        fi
        [[ -z $p && -n $value ]] && p=$value
    done
    # Array job submitted with a %A/%a template: turn it back into a glob.
    if [[ -n $p && $p == *%* ]]; then
        shown=$(scontrol show job "$id" 2>/dev/null | tr ' ' '\n')
        array_id=$(sed -n 's/^ArrayJobId=//p' <<<"$shown" | head -n1)
        name=$(sed -n 's/^JobName=//p' <<<"$shown" | head -n1)
        p=${p//%A/${array_id:-${id%%_*}}}
        p=${p//%j/${array_id:-${id%%_*}}}
        p=${p//%x/$name}
        p=${p//%a/*}
        p=$(ls -t $p 2>/dev/null | head -n1)
        if [[ -n $p ]]; then
            printf '%s' "$p"
            return 0
        fi
    fi
    while IFS= read -r dir; do
        p=$(ls -t "$dir"/*"$id"*.out 2>/dev/null | head -n1)
        if [[ -n $p ]]; then
            printf '%s' "$p"
            return 0
        fi
    done < <(log_dirs)
    return 1
}

hbytes_b() {
    local b=${1:-0}
    if ((b >= 1073741824)); then
        printf '%d.%dG' $((b / 1073741824)) $(((b % 1073741824) * 10 / 1073741824))
    elif ((b >= 1048576)); then
        printf '%d.%dM' $((b / 1048576)) $(((b % 1048576) * 10 / 1048576))
    elif ((b >= 1024)); then
        printf '%dK' $((b / 1024))
    else
        printf '%dB' "$b"
    fi
}

fs_paths() {  # newline-separated paths whose filesystems are reported
    local raw p
    raw=$(config_value FS_PATHS || true)
    if [[ -n $raw ]]; then
        local IFS=:
        for p in $raw; do
            p=${p/#\~/$HOME}
            [[ -e $p ]] && printf '%s\n' "$p"
        done
        return 0
    fi
    [[ -d ${HOME:-} ]] && printf '%s\n' "$HOME"
}

fs_probe() {  # run df with a short timeout so a stuck mount cannot freeze the dashboard
    if command -v timeout >/dev/null 2>&1; then
        timeout 2 "$@"
    else
        "$@"
    fi
}

io_sectors() {  # whole-device sector counters: "read written"
    local list=$1
    awk -v list="$list" 'BEGIN {
            n = split(list, a, " ")
            for (i = 1; i <= n; i++) keep[a[i]] = 1
        }
        keep[$3] { r += $6; w += $10 }
        END { print r + 0, w + 0 }' /proc/diskstats
}

io_rate() {  # local disk throughput over 1 s, bytes/s formatted
    local r0 w0 r1 w1 dr dw f
    local -a devs=()
    [[ -r /proc/diskstats ]] || return 1
    for f in /sys/block/*; do
        [[ -e $f ]] && devs+=("${f##*/}")
    done
    ((${#devs[@]})) || return 1
    read -r r0 w0 < <(io_sectors "${devs[*]}")
    sleep 1
    read -r r1 w1 < <(io_sectors "${devs[*]}")
    dr=$(((r1 - r0) * 512))
    dw=$(((w1 - w0) * 512))
    ((dr < 0)) && dr=0
    ((dw < 0)) && dw=0
    printf 'r %s/s w %s/s' "$(hbytes_b "$dr")" "$(hbytes_b "$dw")"
}

fs_line() {  # filesystem space and local disk throughput, one compact line
    local p line fs blocks used avail cap mnt pct c label ino rate out='' sep=''
    local -A seen=()
    local -a paths=()
    mapfile -t paths < <(fs_paths)
    for p in "${paths[@]}"; do
        line=$(fs_probe df -P -k "$p" 2>/dev/null | awk 'NR==2')
        [[ -n $line ]] || continue
        read -r fs blocks used avail cap mnt <<<"$line"
        [[ -n ${mnt:-} ]] || continue
        [[ -n ${seen[$mnt]:-} ]] && continue
        seen[$mnt]=1
        if [[ $fs == /dev/* || ${#fs} -gt 14 ]]; then label=$mnt; else label=$fs; fi
        pct=${cap%\%}
        c=$C0
        if [[ $pct =~ ^[0-9]+$ ]]; then
            if ((pct >= 90)); then c=$CR
            elif ((pct >= 75)); then c=$CY
            else c=$CG; fi
        fi
        label+=" ${c}${cap}${C0} ($(hbytes "$avail") free"
        ino=$(fs_probe df -P -i "$p" 2>/dev/null | awk 'NR==2 {print $5}')
        [[ -n $ino && $ino != - ]] && label+=", ino $ino"
        label+=")"
        out+="${sep}${label}"
        sep=' · '
    done
    [[ -n $out ]] || return 0
    if rate=$(io_rate); then
        out+=" · io ${rate}"
    fi
    printf '%sFS%s  %s\n' "$CD" "$C0" "$out"
}

elapsed_sec() {
    local e=${1:-0} d=0 h=0 m=0 s=0
    e=${e%%.*}          # sstat reports CPU time as MM:SS.000
    if [[ $e == *-* ]]; then
        d=${e%%-*}
        e=${e#*-}
    fi
    IFS=: read -r a b c <<<"$e"
    if [[ -n ${c:-} ]]; then
        h=$a
        m=$b
        s=$c
    else
        m=$a
        s=$b
    fi
    printf '%d' $((10#$d * 86400 + 10#$h * 3600 + 10#$m * 60 + 10#$s))
}

job_usage() {  # jobid elapsed cpus -> "mem|used/requested cores", one sstat call
    local id=$1 elapsed=$2 cpus=${3:-1} t rss out sum=0 n=0 v m=0 mk='' es cpu='' mem=''
    [[ $cpus =~ ^[0-9]+$ ]] && ((cpus > 0)) || cpus=1
    es=$(elapsed_sec "$elapsed")
    out=$(sstat -j "${id}.batch" -n -P --format=AveCPU,MaxRSS 2>/dev/null)
    if [[ -z $out && $id == *_* ]]; then
        out=$(sstat -a -j "${id%%_*}" -n -P --format=JobID,AveCPU,MaxRSS 2>/dev/null |
            awk -F'|' -v id="$id" '$1 == id || index($1, id ".") == 1 { print $2 "|" $3; exit }')
    fi
    while IFS='|' read -r t rss; do
        [[ -n $t && $t != 0 ]] && {
            v=$(elapsed_sec "$t")
            sum=$((sum + v))
            n=$((n + 1))
        }
        if [[ -n $rss && $rss != 0 ]]; then
            mk=$(mem_kib "$rss")
            ((mk > m)) && m=$mk
        fi
    done <<<"$out"
    ((m > 0)) && mem=$(hbytes "$m")
    if ((n > 0 && es > 0)); then
        cpu=$(awk -v s="$sum" -v n="$n" -v e="$es" -v c="$cpus" \
            'BEGIN { printf "%.1f/%d", s / n / e, c }')
    fi
    printf '%s|%s' "$mem" "$cpu"
}

fmt_sec() {
    local s=${1:-0}
    if ((s >= 3600)); then
        printf '%d:%02d:%02d' $((s / 3600)) $((s % 3600 / 60)) $((s % 60))
    else
        printf '%d:%02d' $((s / 60)) $((s % 60))
    fi
}

cmd_io() {
    local id=${1:-} line name state elapsed limit node rss cpu
    local rchar wchar syscr syscw kv log size1 size2 rate probe out
    [[ -n $id ]] || die "usage: slurm io <jobid>"

    line=$(squeue -h -j "$id" -o "%j|%T|%M|%l|%R" 2>/dev/null | head -n1)
    if [[ -n $line ]]; then
        IFS='|' read -r name state elapsed limit node <<<"$line"
    else
        line=$(sacct -j "$id" -X -n -P --format=JobName,State,Elapsed,Timelimit,NodeList 2>/dev/null | head -n1)
        [[ -n $line ]] || die "no job $id"
        IFS='|' read -r name state elapsed limit node <<<"$line"
        state=${state%% *}
    fi

    printf '%s  %s  %s  %s\n' "$id" "$name" "$state" "$node"
    printf '  elapsed  %s / %s\n' "$elapsed" "$limit"

    line=$(sstat -j "${id}.batch" -n -P --format=MaxRSS,AveCPU 2>/dev/null | head -n1)
    if [[ -n $line ]]; then
        IFS='|' read -r rss cpu <<<"$line"
        [[ -n $rss && $rss != 0 ]] && printf '  mem      %s\n' "$(hbytes "${rss%K}")"
        [[ -n $cpu ]] && printf '  cpu      %s\n' "$cpu"
    fi

    if [[ $state == RUNNING ]]; then
        probe='p=$(ps -u "$USER" -o pid=,rss= --sort=-rss | awk "NR==1{print \$1}"); [ -n "$p" ] && awk "/^rchar|^wchar|^syscr|^syscw/{printf \"%s=%s \", \$1, \$2}" /proc/$p/io'
        out=$(srun --jobid="$id" --overlap --ntasks=1 --cpus-per-task=1 bash -c "$probe" 2>/dev/null | tail -n1)
        rchar=0 wchar=0 syscr=0 syscw=0
        for kv in $out; do
            case $kv in
                rchar=*) rchar=${kv#*=} ;;
                wchar=*) wchar=${kv#*=} ;;
                syscr=*) syscr=${kv#*=} ;;
                syscw=*) syscw=${kv#*=} ;;
            esac
        done
        if ((rchar > 0 || wchar > 0)); then
            printf '  io       read %s  write %s\n' "$(hbytes_b "$rchar")" "$(hbytes_b "$wchar")"
            ((syscw > 0)) && printf '  writes   %d calls  avg %d B/call\n' "$syscw" $((wchar / syscw))
        else
            printf '  io       (srun probe unavailable)\n'
        fi
    fi

    log=$(log_path "$id")
    if [[ -n $log && -f $log ]]; then
        size1=$(stat -c %s "$log" 2>/dev/null || echo 0)
        sleep 3
        size2=$(stat -c %s "$log" 2>/dev/null || echo 0)
        rate=$(((size2 - size1) / 3))
        printf '  log      %s  %s  +%s/s\n' "${log##*/}" "$(hbytes_b "$size2")" "$(hbytes_b "$rate")"
    fi
}

mem_kib() {  # "189M" -> KiB as an integer; empty -> 0
    awk -v v="${1:-0}" 'BEGIN {
        n = v + 0
        u = substr(v, length(v), 1)
        if (u == "K") n *= 1
        else if (u == "M") n *= 1024
        else if (u == "G") n *= 1048576
        else if (u == "T") n *= 1073741824
        printf "%d", n
    }'
}

task_of() {  # taskid jobid: true when the sstat row belongs to the job
    [[ $1 == "$2" || $1 == "$2".* || $1 == "$2"_* ]]
}

cmd_ps() {  # per-task CPU and memory; summary unless a job ID is given
    local want=${1:-} interval=${2:-60} id jid cpu rss name part left tasks busy total memmax peak
    local detail=0
    local -a ids=()
    local -A c0=() c1=() mem=()
    [[ $interval =~ ^[0-9]+$ ]] || die "usage: slurm ps [jobid] [seconds]"

    if [[ -n $want && $want != all ]]; then
        detail=1
        ids=("$want")
    else
        mapfile -t ids < <(squeue --me -h -t R -o "%i" 2>/dev/null |
            sed 's/_[0-9][0-9]*$//' | awk '!seen[$0]++')
        ((${#ids[@]})) || die "no running jobs"
    fi

    for id in "${ids[@]}"; do
        while IFS='|' read -r jid cpu rss; do
            [[ -n $jid ]] || continue
            c0[$jid]=$(elapsed_sec "${cpu:-0}")
            mem[$jid]=$(mem_kib "$rss")
        done < <(sstat -a -j "$id" -P -n --format=JobID,AveCPU,MaxRSS 2>/dev/null)
    done

    sleep "$interval"

    for id in "${ids[@]}"; do
        while IFS='|' read -r jid cpu rss; do
            [[ -n $jid ]] || continue
            c1[$jid]=$(elapsed_sec "${cpu:-0}")
            mem[$jid]=$(mem_kib "$rss")
        done < <(sstat -a -j "$id" -P -n --format=JobID,AveCPU,MaxRSS 2>/dev/null)
    done

    if ((detail)); then
        IFS='|' read -r name part left < <(squeue -h -j "$want" -o "%j|%P|%L" 2>/dev/null | head -n1)
        tasks=0 busy=0 total=0 memmax=0
        for jid in "${!c0[@]}"; do
            task_of "$jid" "$want" || continue
            ((tasks++))
            if [[ -n ${c1[$jid]:-} ]] && ((c1[$jid] > c0[$jid])); then
                ((busy++))
                total=$((total + c1[$jid] - c0[$jid]))
            fi
            ((mem[$jid] > memmax)) && memmax=${mem[$jid]}
        done
        peak=$(hbytes "$memmax"); [[ -n $peak ]] || peak='-'
        printf '\n%s%s%s  %s  ·  %s  ·  %d tasks  ·  %s cores  ·  peak %s\n' \
            "$CG" "$want" "$C0" "${name:-?}" "${part:-?}" "$tasks" \
            "$(awk -v s="$total" -v t="$interval" 'BEGIN { printf "%.1f", s / t }')" "$peak"
        if ((tasks == 0)); then
            printf '  %sno sstat data: the job ended or its step is not visible%s\n' "$CY" "$C0"
            return 0
        fi
        printf '  %-16s %10s %9s %8s\n' TASK 'CPU TIME' CORES MEM
        while IFS= read -r jid; do
            task_of "$jid" "$want" || continue
            cpu=$(awk -v a="${c0[$jid]}" -v b="${c1[$jid]:-${c0[$jid]}}" -v t="$interval" \
                'BEGIN { printf "%.2f", (b - a) / t }')
            if [[ $cpu == 0.00 ]]; then
                printf '  %-16s %10s %s%9s%s %8s\n' "$jid" "$(fmt_sec "${c0[$jid]}")" "$CD" "$cpu" "$C0" "$(hbytes "${mem[$jid]}")"
            else
                printf '  %-16s %10s %s%9s%s %8s\n' "$jid" "$(fmt_sec "${c0[$jid]}")" "$CG" "$cpu" "$C0" "$(hbytes "${mem[$jid]}")"
            fi
        done < <(printf '%s\n' "${!c0[@]}" |
            awk -F'_' '{ printf "%d %s\n", (NF > 1 ? $2 + 0 : 0), $0 }' | sort -n | cut -d' ' -f2-)
    else
        printf '\n%sRUNNING%s  %s  ·  %ds sample\n' "$CD" "$C0" "$(date +%H:%M)" "$interval"
        printf '  %-8s %-16s %-9s %6s %5s %8s %8s\n' JOBID NAME PARTITION TASKS BUSY PEAK CORES
        for id in "${ids[@]}"; do
            IFS='|' read -r name part left < <(squeue -h -j "$id" -o "%j|%P|%L" 2>/dev/null | head -n1)
            tasks=0 busy=0 total=0 memmax=0
            for jid in "${!c0[@]}"; do
                task_of "$jid" "$id" || continue
                ((tasks++))
                if [[ -n ${c1[$jid]:-} ]] && ((c1[$jid] > c0[$jid])); then
                    ((busy++))
                    total=$((total + c1[$jid] - c0[$jid]))
                fi
                ((mem[$jid] > memmax)) && memmax=${mem[$jid]}
            done
            if [[ $tasks -eq 0 && ( -z $name || $name == '?' ) ]]; then continue; fi
            peak=$(hbytes "$memmax"); [[ -n $peak ]] || peak='-'
            printf '  %-8s %-16s %-9s %6s %s%5s%s %8s %8s\n' \
                "$id" "${name:-ended}" "${part:-?}" "$tasks" \
                "$([[ $busy -eq 0 ]] && printf '%s' "$CR")" "$busy" "$C0" \
                "$peak" \
                "$(awk -v s="$total" -v t="$interval" 'BEGIN { printf "%.1f", s / t }')"
        done
    fi
    printf '\n%sCORES is CPU-time growth over %ds. Slurm samples sstat every 30-60 s, so a shorter interval can read 0.00 for a busy task.%s\n' \
        "$CD" "$interval" "$C0"
}

cmd_eta() {
    local id=${1:-} log last cur='' total='' state elapsed secs rate eta
    local chunk start end last_img
    [[ -n $id ]] || die "usage: slurm eta <jobid>"
    log=$(log_path "$id")
    [[ -n $log && -f $log ]] || die "no log for $id"

    last=$(grep -oE '\[[[:space:]]*[0-9]+/[0-9]+\]' "$log" 2>/dev/null | tail -n1)
    if [[ -n $last ]]; then
        cur=${last#[}
        cur=${cur%%/*}
        cur=${cur// /}
        total=${last#*/}
        total=${total%]}
    else
        chunk=$(grep -oE 'chunk [0-9]+-[0-9]+' "$log" 2>/dev/null | head -n1)
        [[ -n $chunk ]] || die "no progress marker in ${log##*/}"
        chunk=${chunk#chunk }
        start=${chunk%-*}
        end=${chunk#*-}
        last_img=$(grep -oE 'Image [0-9]+ done' "$log" 2>/dev/null | tail -n1 | grep -oE '[0-9]+')
        [[ -n $last_img ]] || last_img=$start
        cur=$((10#$last_img - 10#$start + 1))
        total=$((10#$end - 10#$start + 1))
    fi

    state=$(squeue -h -j "$id" -o "%T" 2>/dev/null | head -n1)
    elapsed=$(squeue -h -j "$id" -o "%M" 2>/dev/null | head -n1)
    if [[ -z $state ]]; then
        IFS='|' read -r state elapsed < <(sacct -j "$id" -X -n -P --format=State,Elapsed 2>/dev/null | head -n1)
        state=${state%% *}
    fi
    elapsed=${elapsed:-0:00}

    printf 'job %s  %s  progress %d/%d  elapsed %s\n' "$id" "$state" "$cur" "$total" "$elapsed"

    if ((cur >= total)); then
        if [[ $state == COMPLETED ]]; then
            printf '  completed in %s\n' "$elapsed"
        else
            printf '  progress complete; finalizing (save/cleanup)\n'
        fi
        return
    fi
    ((cur > 0)) || return

    secs=$(elapsed_sec "$elapsed")
    ((secs > 0)) || return
    rate=$(awk -v c="$cur" -v s="$secs" 'BEGIN { printf "%.2f", c / s * 60 }')
    eta=$(awk -v c="$cur" -v t="$total" -v s="$secs" 'BEGIN { printf "%d", (t - c) * s / c }')
    printf '  rate     %s items/min\n  eta      %s\n' "$rate" "$(fmt_sec "$eta")"
}

cmd_cancel() {
    local id=${1:-}
    [[ -n $id ]] || die "usage: slurm k <jobid>"
    scancel "$id" && echo "cancelled $id"
}

cmd_dirs() {
    local dir n=0
    while IFS= read -r dir; do
        printf '  %s\n' "$dir"
        ((n++))
    done < <(log_dirs)
    ((n)) || printf '  (none found; set SLURM_LOG_DIRS or LOG_DIRS in %s)\n' "$CONFIG_FILE"
    printf '\n%sjob logs come from scontrol StdOut first, then these directories.%s\n' "$CD" "$C0"
}

cmd_help() {
    cat <<'EOF'
slurm              dashboard: running, queued, failures today
slurm q            queue, one line per job
slurm h [n]        recent jobs today (default 15)
slurm l [id]       follow the log of a job or array task
slurm w [sec]      live dashboard (default 5 s)
slurm why <id>     why a job is pending, or how it ended
slurm ps [id] [s]  CPU cores in use and memory per task (default: all, 10 s)
slurm io <id>      live memory, disk I/O, log growth
slurm eta <id>     progress and ETA from [n/N] in the log
slurm dirs         which log directories are searched
slurm k <id>       cancel a job
EOF
}

case ${1:-} in
'' | status | dash) cmd_dashboard ;;
__keys) cmd_keys ;;
q | queue) cmd_queue ;;
h | hist | history) shift; cmd_history "${1:-15}" ;;
l | log | logs) shift; cmd_log "${1:-}" ;;
w | watch) shift; cmd_watch "${1:-5}" ;;
why) shift; cmd_why "${1:-}" ;;
ps | p | top) shift; cmd_ps "${1:-}" "${2:-10}" ;;
io) shift; cmd_io "${1:-}" ;;
eta) shift; cmd_eta "${1:-}" ;;
dirs) cmd_dirs ;;
k | kill | cancel) shift; cmd_cancel "${1:-}" ;;
-h | --help | help) cmd_help ;;
*) die "unknown command: $1 (try: slurm help)" ;;
esac
