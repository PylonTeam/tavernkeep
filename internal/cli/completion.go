package cli

// Bash 4+ loads this file on demand. Only the two dynamic completions need
// the CLI, and both use the dedicated one-value-per-line read interface.
const bashCompletion = `# bash completion for pylon
_pylon() {
    local cur=${COMP_WORDS[COMP_CWORD]} i=1 cmd id option item
    local -a global=() choices=() commands=(status start stop restart logs console worlds select generate help)
    COMPREPLY=()

    while (( i < COMP_CWORD )); do
        case ${COMP_WORDS[i]} in
            --config|--socket)
                if (( i + 1 == COMP_CWORD )); then
                    compopt -o filenames 2>/dev/null || :
                    mapfile -t COMPREPLY < <(compgen -f -- "$cur")
                    return 0
                fi
                global+=("${COMP_WORDS[i]}" "${COMP_WORDS[i+1]}")
                ((i+=2)) ;;
            --config=*|--socket=*) global+=("${COMP_WORDS[i]}"); ((i+=1)) ;;
            *) break ;;
        esac
    done

    local remaining=$((COMP_CWORD - i))
    cmd=${COMP_WORDS[i]}
    if (( remaining == 0 )); then
        if [[ $cur == -* ]]; then
            choices=(--help)
        else
            choices=("${commands[@]}")
        fi
    elif (( remaining == 1 )); then
        case $cmd in
            help) choices=("${commands[@]}" completion) ;;
            completion) choices=(bash) ;;
            status|start|stop|restart|logs|console|worlds|select|generate)
                if [[ $cur == -* ]]; then
                    choices=(--help)
                else
                    while IFS= read -r id; do
                        [[ $cmd != generate || $id == adventure-* ]] || continue
                        if [[ $id =~ ^[a-z][a-z0-9-]{0,62}$ ]]; then choices+=("$id"); fi
                    done < <(pylon "${global[@]}" __complete 2>/dev/null)
                fi ;;
            *) return 0 ;;
        esac
    else
        id=${COMP_WORDS[i+1]}
        [[ $id =~ ^[a-z][a-z0-9-]{0,62}$ ]] || return 0
        case $cmd in
            worlds)
                (( remaining == 2 )) || return 0
                choices=(--ids --help) ;;
            select)
                (( remaining == 2 )) || return 0
                while IFS= read -r item; do
                    if [[ $item =~ ^[A-Za-z0-9_][A-Za-z0-9_.-]*$ ]]; then choices+=("$item"); fi
                done < <(pylon "${global[@]}" __complete "$id" 2>/dev/null) ;;
            generate)
                (( remaining > 2 )) || return 0
                case ${COMP_WORDS[COMP_CWORD-1]} in
                    --difficulty) choices=(classic expert master journey) ;;
                    --evil) choices=(random corruption crimson) ;;
                    --seed) return 0 ;;
                    *) choices=(--difficulty --evil --seed --help) ;;
                esac ;;
            stop|restart)
                (( remaining == 2 )) || return 0
                # Only suggest bypassing confirmation after an explicit "--".
                [[ $cur == --* ]] || return 0
                choices=(--yes --help) ;;
            logs)
                local follow=0 lines=0
                ((i+=2))
                while (( i < COMP_CWORD )); do
                    option=${COMP_WORDS[i]}
                    ((i+=1))
                    case $option in
                        -f|--follow) follow=1 ;;
                        -n|--lines)
                            (( i < COMP_CWORD )) || return 0
                            [[ ${COMP_WORDS[i]} =~ ^[0-9]+$ ]] || return 0
                            ((i+=1))
                            lines=1 ;;
                        *) return 0 ;;
                    esac
                done
                if [[ $cur == --* ]]; then
                    (( follow )) || choices+=(--follow)
                    (( lines )) || choices+=(--lines)
                    choices+=(--help)
                else
                    (( follow )) || choices+=(-f)
                    (( lines )) || choices+=(-n)
                    [[ -z $cur ]] || choices+=(-h)
                fi ;;
            *) return 0 ;;
        esac
    fi

    local -A seen=()
    for item in "${choices[@]}"; do
        if [[ $item == "$cur"* && ! ${seen[$item]+set} ]]; then
            COMPREPLY+=("$item")
            seen[$item]=1
        fi
    done
    return 0
}
complete -F _pylon pylon
`
