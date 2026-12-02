# source scripts/dev-env.sh — Go toolchain for this shared dev host.
# The production vpnpanel app runs on this machine: keep builds small and low priority.
export PATH="$HOME/.local/go/bin:$HOME/go/bin:$PATH"
export GOFLAGS="-p=1" GOMAXPROCS=2 CGO_ENABLED=0
alias go='nice -n 19 go'
gobuild() { nice -n 19 go build "$@"; }
gotest()  { nice -n 19 go test "$@"; }
