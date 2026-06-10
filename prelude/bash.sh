# BASH Debugger Prelude
# Sourced before user script to set up execution hooks.

shopt -s extdebug

_db_pipe_in="$DEBUG_PIPE_IN"
_db_pipe_out="$DEBUG_PIPE_OUT"
_db_breakpoints_file="$DEBUG_BREAKPOINTS_FILE"

# Open named pipes on dedicated file descriptors
exec 8< "$_db_pipe_in"
exec 9> "$_db_pipe_out"

_db_stepping=1
_db_step_depth=0

# Save initial globals to help identify local variables later
_db_initial_globals=" BASH BASH_COMMAND BASH_VERSINFO BASH_VERSION COMP_WORDBREAKS DIRSTACK EUID GROUPS HISTSIZE HOME HOSTNAME IFS LANG LC_ALL LOGNAME MACHTYPE MAILPATH OPTERR OPTIND OSTYPE PATH PPID PS1 PS2 PS3 PS4 PWD SHELL SHELLOPTS SHLVL TERM UID USER _ "
for _db_var in $(compgen -v); do
    _db_initial_globals+=" $_db_var "
done

_db_dump_variables() {
    # Print variables using declare -p
    declare -p | while read -r _db_line; do
        # Skip internal debugger variables
        if [[ "$_db_line" =~ declare\ -[a-zA-Z-]*\ _db_ ]] || [[ "$_db_line" =~ declare\ --\ _db_ ]]; then
            continue
        fi
        
        # Extract variable name from declare statement
        local _db_varname
        if [[ "$_db_line" =~ ^declare\ -[a-zA-Z-]+\ ([a-zA-Z0-9_]+) ]] || [[ "$_db_line" =~ ^declare\ --\ ([a-zA-Z0-9_]+) ]]; then
            _db_varname="${BASH_REMATCH[1]}"
            # Skip loop variable and temporary variables
            [[ "$_db_varname" == "_db_line" || "$_db_varname" == "_db_varname" || "$_db_varname" == "_db_is_local" ]] && continue
            
            # Determine scope
            local _db_is_local="true"
            if [[ "$_db_initial_globals" == *" $_db_varname "* ]]; then
                _db_is_local="false"
            fi
            
            # Print in format: SCOPE|NAME|DECLARATION
            echo "$_db_is_local|$_db_varname|$_db_line"
        fi
    done
    echo "END_VARS"
}

_db_trap() {
    local _db_exit_code=$?
    local _db_line="$1"
    local _db_file="${BASH_SOURCE[1]}"
    local _db_cmd="$BASH_COMMAND"
    local _db_current_depth=${#BASH_SOURCE[@]}
    
    # Do not debug debugger functions, the prelude itself, or subshell commands
    if [[ "$_db_file" == *"prelude/bash.sh" || -z "$_db_file" || $BASH_SUBSHELL -gt 0 ]]; then
        return 0
    fi
    
    # Check if breakpoint hit
    local _db_hit_bp=0
    if [[ -f "$_db_breakpoints_file" ]]; then
        if grep -qxF "$_db_file:$_db_line" "$_db_breakpoints_file"; then
            _db_hit_bp=1
        fi
    fi
    
    # Determine if we should halt
    local _db_should_halt=0
    if (( _db_hit_bp )); then
        _db_should_halt=1
    elif (( _db_stepping )); then
        if (( _db_step_depth == 0 )); then
            # Step Info (always stop)
            _db_should_halt=1
        elif (( _db_current_depth <= _db_step_depth )); then
            # Step Over / Out depth reached
            _db_should_halt=1
        fi
    fi
    
    if (( _db_should_halt )); then
        # Reconstruct call stack
        local _db_stack_str=""
        local _db_i
        for ((_db_i=1; _db_i<${#BASH_SOURCE[@]}; _db_i++)); do
            local _db_sf="${BASH_SOURCE[_db_i]}"
            local _db_sl="${BASH_LINENO[_db_i-1]}"
            local _db_sfn="${FUNCNAME[_db_i]}"
            [[ -z "$_db_sfn" ]] && _db_sfn="main"
            _db_stack_str+="${_db_sfn}:${_db_sf}:${_db_sl},"
        done
        
        # Notify host that we stopped
        echo "STOPPED:file=$_db_file;line=$_db_line;stack=$_db_stack_str;cmd=$_db_cmd" >&9
        
        # Command listener loop
        while true; do
            local _db_host_cmd=""
            local _db_host_args=""
            if read -r _db_host_cmd _db_host_args <&8; then
                case "$_db_host_cmd" in
                    "VARS")
                        _db_dump_variables >&9
                        ;;
                    "CONT")
                        _db_stepping=0
                        _db_step_depth=0
                        break
                        ;;
                    "STEP")
                        _db_stepping=1
                        _db_step_depth=0
                        break
                        ;;
                    "STEP_OVER")
                        _db_stepping=1
                        _db_step_depth="$_db_current_depth"
                        break
                        ;;
                    "STEP_OUT")
                        _db_stepping=1
                        _db_step_depth=$(( _db_current_depth - 1 ))
                        break
                        ;;
                    "TERMINATE")
                        exit 1
                        ;;
                esac
            else
                # Pipe closed, exit shell
                exit 1
            fi
        done
    fi
    
    return 0
}

# Hook the trap
trap '_db_trap $LINENO' DEBUG
