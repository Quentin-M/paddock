package sandbox

// The shell code a session hands to zsh and bash.

// zshHook is what `hook zsh` prints, with the binary's path and the follow directory filled in.
const zshHook = `# paddock: after every cd, enter the devenv project there, sandboxed when it says so.
_sbx_due=1
_sbx_chpwd() { _sbx_due=1 }
_sbx_precmd() {
  local rc=$? follow=@FOLLOW@/$$
  while (( _sbx_due )); do
    _sbx_due=0
    command @SELF@ enter --hook
    [[ -r $follow ]] && builtin cd -- "$(<$follow)"
  done
  return $rc
}
typeset -ag precmd_functions chpwd_functions
(( ${precmd_functions[(I)_sbx_precmd]} )) || precmd_functions=(_sbx_precmd $precmd_functions)
(( ${chpwd_functions[(I)_sbx_chpwd]} )) || chpwd_functions+=(_sbx_chpwd)
`

// leaveHook goes into the rc of a shell the hook started: leaving the project ends the sandbox,
// and the shell outside follows. A directory outside the project cannot even be entered from
// inside (zsh then stays put without an error), so cd to one leaves for it instead; an alias on
// cd would hide that.
const leaveHook = `_sbx_leave() { print -rn -- ${1:a} >| $SBX_DIR/exit-dir; exit }
_sbx_chpwd() { [[ $PWD == $SBX_PROJECT(|/*) ]] || _sbx_leave $PWD }
chpwd_functions+=(_sbx_chpwd)
unalias cd 2>/dev/null
function cd {
  if [[ $# == 1 && $1 != [-+]* && ${1:a} != $SBX_PROJECT(|/*) ]]; then _sbx_leave $1; fi
  builtin cd "$@"
}
`

// upScript starts a project's services inside the sandbox; the reaper stops them.
const upScript = `#!/usr/bin/env bash
# Start this project's services inside the sandbox. They stop when the sandbox does.
set -m
mkdir -p "$SBX_DIR/log"
_start() {
  "$3" >"$SBX_DIR/log/$1.log" 2>&1 &
  echo "$! $2" >>"$SBX_DIR/services"
  echo "started $1, log: $SBX_DIR/log/$1.log"
}
`

// The first process inside stays as the sandbox's supervisor, with a reaper beside it. When the
// supervisor ends, or the session directory vanishes, the reaper kills every process it may
// signal, and the sandbox lets it signal itself only (Seatbelt's rule, or a PID namespace):
// membership is the kernel's, whatever a process did to its environment, group or parent. The
// supervisor first proves that fence against the launcher outside, and starts no reaper if the
// launcher is reachable. Because the
// kill is the reaper's, the supervisor ends with the command's own status, which is what nono
// records.
const supervisor = `
trap : INT QUIT TERM HUP
case ${PATH%%:*} in */nono-shim-*) _sbx_shim=${PATH%%:*}: ;; *) _sbx_shim= ;; esac
source "$0/session.sh"
if kill -0 "$SBX_LAUNCHER" 2>/dev/null; then _sbx_fenced=; else _sbx_fenced=1; fi
# A sandbox starts from the OS's own PATH; a plain session keeps the host's.
if [[ -n ${SBX_SANDBOXED:-} ]]; then PATH=$SBX_DIR/bin:$SBX_BASE_PATH; else PATH=$SBX_DIR/bin:$PATH; fi
# Linux: the loopback ports that lead out, up before anything uses them.
[[ -r $0/bridge.sh ]] && source "$0/bridge.sh"
# Each service gets its own stop signal and up to two seconds to end cleanly.
_sbx_stop_services() {
  [[ -s $SBX_DIR/services ]] || return 0
  while read -r _p _s; do kill -"$_s" -- -"$_p"; done <"$SBX_DIR/services"
  for _i in {1..40}; do
    _up=
    while read -r _p _s; do kill -0 -- -"$_p" && _up=1; done <"$SBX_DIR/services"
    [[ -z $_up ]] && break
    read -r -t 0.05 -u 9
  done
}
# kill -1 on the host would end every process of this user: a plain session never reaps.
if [[ -n $_sbx_fenced && -n ${SBX_SANDBOXED:-} ]]; then
  # The fifo is only a clock: reading it with a timeout sleeps without starting a process.
  mkfifo "$SBX_DIR/tick"
  exec 9<>"$SBX_DIR/tick"
  (
    while [[ -d $SBX_DIR ]] && kill -0 $$ 2>/dev/null; do read -r -t 0.05 -u 9; done
    _sbx_stop_services
    : >"$SBX_DIR/reaped"
    kill -KILL -1
  ) </dev/null >/dev/null 2>&1 &
fi
# A task exports variables as name\0base64(value)\0 pairs.
_sbx_exports() {
  local k v
  while IFS= read -r -d "" k && IFS= read -r -d "" v; do
    export "$k=$(printf %s "$v" | base64 --decode)"
  done <"$SBX_DIR/exports"
}
_sbx_rc=1
source "$0/env.sh" >&2
if source "$0/tasks.sh" && _sbx_tasks; then
  eval "${shellHook:-}" >&2
  # The session's own commands (paddock, up, ssh) win over the project's.
  export PATH=$_sbx_shim$SBX_DIR/bin:$PATH; export SBX_PATH=$PATH
  cd -- "$SBX_START" && { _sbx_rc=0; "$@" 9>&- || _sbx_rc=$?; }
fi
echo $_sbx_rc >"$SBX_DIR/rc"
# A PID namespace ends with its first process, before the reaper could stop the services.
if [[ -n $_sbx_fenced && -n ${SBX_PIDNS:-} ]]; then
  _sbx_stop_services
  : >"$SBX_DIR/reaped"
fi
exit $_sbx_rc
`

// sshScript is ssh inside a sandbox: through the session proxy to a host network.allow names, with
// the host's agent. The keys never enter; the agent signs outside.
const sshScript = `#!/bin/sh
exec @SSH@ @CONFIG@-o "ProxyCommand=@SELF@ tunnel %h %p" -o IdentityAgent=SSH_AUTH_SOCK -o UpdateHostKeys=no -o ControlMaster=no -o ControlPath=none "$@"
`
