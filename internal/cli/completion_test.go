package cli

import (
	"os/exec"
	"strings"
	"testing"
)

func TestBashCompletion(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil || strings.Contains(bash, "WindowsApps") {
		t.Skip("Bash unavailable")
	}
	// No command on PATH. Only this fixture can answer the completion queries.
	script := `set -eu
pylon() { echo "unexpected invocation at load"; }
` + bashCompletion + `
[[ $(complete -p pylon) == 'complete -F _pylon pylon' ]]
world=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
pylon() {
    if [[ $# == 1 && $1 == __complete ]]; then
        printf '%s\n' adventure-1 adventure-2 duels-1 'not an id' '$(echo oops)'
    elif [[ $# == 2 && $1 == __complete && $2 == adventure-1 ]]; then
        printf '%s\n' "$world" abcdef012345 Adventure_208
    elif [[ $# == 6 && $1 == --config && $2 == 'host config' && $3 == --socket &&
            $4 == '/tmp/host.sock' && $5 == __complete && $6 == adventure-1 ]]; then
        printf '%s\n' "$world" "$world" 'untrusted text' '$(echo oops)'
    else
        printf 'unexpected-call\n'
    fi
}
check() {
    local want=$1
    shift
    COMP_WORDS=(pylon "$@")
    COMP_CWORD=$#
    _pylon
    if [[ ${COMPREPLY[*]} != "$want" ]]; then
        printf 'pylon %s: got <%s>, want <%s>\n' "$*" "${COMPREPLY[*]}" "$want"
        exit 1
    fi
}
check 'status start stop restart logs console worlds select generate help' ''
check 'console' con
check 'console' help con
check '' console adventure-1 ''
check 'status start' sta
check '--help' --
check '' --c
check '' com
check 'bash' completion ''
check 'completion' help com
check 'restart' help res
check 'completion_test.go' --config completion_t
check 'completion_test.go' --socket completion_t
check 'adventure-1 adventure-2 duels-1' status ''
check 'adventure-1 adventure-2' generate ''
check '' generate du
for cmd in status start stop restart worlds select generate logs console; do
    check 'adventure-1 adventure-2' "$cmd" adv
done
check "$world" select adventure-1 0
check 'abcdef012345' select adventure-1 a
check 'Adventure_208' select adventure-1 Adv
check '--ids --help' worlds adventure-1 ''
check '--ids' worlds adventure-1 --i
check '' worlds adventure-1 --ids ''
check "$world" --config 'host config' --socket /tmp/host.sock select adventure-1 012
check 'status start stop restart logs console worlds select generate help' --config 'host config' --socket /tmp/host.sock ''
check '' select --bad ''
check '' generate adventure-1 ''
check '--difficulty --evil --seed --help' generate adventure-1 World ''
check 'classic expert master journey' generate adventure-1 World --difficulty ''
check 'corruption crimson' generate adventure-1 World --difficulty expert --evil c
check '' generate adventure-1 World --seed ''
check '' select adventure-1 '$(echo oops)'
for cmd in stop restart; do
    check '' "$cmd" adventure-1 ''
    check '' "$cmd" adventure-1 -
    check '--yes --help' "$cmd" adventure-1 --
    check '--yes' "$cmd" adventure-1 --y
    check '' "$cmd" adventure-1 --yes ''
done
check '-f -n' logs adventure-1 ''
check '-n' logs adventure-1 -f ''
check '-f' logs adventure-1 --lines 25 ''
check '' logs adventure-1 -f -n 25 ''
check '--follow --lines --help' logs adventure-1 --
check '--follow' logs adventure-1 --f
check '-h' logs adventure-1 -h
check '' logs adventure-1 --lines ''
check '--follow --help' logs adventure-1 -n 25 --
check '--lines --help' logs adventure-1 --follow --
check '' unknown ''
`
	cmd := exec.Command(bash, "--noprofile", "--norc")
	cmd.Env = []string{"PATH=/no-such-directory", "LC_ALL=C"}
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("Bash completion: %v\n%s", err, out)
	}
}
