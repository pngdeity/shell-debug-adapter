# ZSH Debugger Prelude
# Sourced before user script to set up execution hooks.

_db_pipe_in="$DEBUG_PIPE_IN"
_db_pipe_out="$DEBUG_PIPE_OUT"
_db_breakpoints_file="$DEBUG_BREAKPOINTS_FILE"

# Open named pipes on dedicated file descriptors
exec 8< "$_db_pipe_in"
exec 9> "$_db_pipe_out"

_db_stepping=1
_db_step_depth=0

# Save initial globals to help identify local variables later
_db_initial_globals=" ARGC HISTSIZE HOME IFS LANG LOGNAME PATH PPID PWD SHELL SHLVL TERM UID USER _ "
for _db_var in ${(k)parameters}; do
    _db_initial_globals+=" $_db_var "
done

_db_dump_variables() {
    # Print variables using typeset -p
    typeset -p | while read -r _db_line; do
        # Skip internal debugger variables
        if [[ "$_db_line" == *"_db_"* ]]; then
            continue
        fi
        
        # Extract variable name from typeset statement
        local _db_varname
        local _db_pattern='^typeset( -[a-zA-Z0-9]+)? ([a-zA-Z0-9_]+)='
        if [[ "$_db_line" =~ $_db_pattern ]]; then
            _db_varname="${match[2]}"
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
    
    # In Zsh, the current file is available in the first element of funcfiletrace
    local _db_file_line="${funcfiletrace[1]}"
    local _db_file="${_db_file_line%%:*}"
    local _db_cmd="$ZSH_DEBUG_CMD"
    local _db_current_depth=${#funcfiletrace[@]}
    
    # Do not debug debugger functions, the prelude itself, or subshell commands
    if [[ "$_db_file" == *"prelude/zsh.sh" || -z "$_db_file" || $ZSH_SUBSHELL -gt 0 ]]; then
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
        for ((_db_i=1; _db_i<=${#funcfiletrace[@]}; _db_i++)); do
            local _db_fl="${funcfiletrace[_db_i]}"
            local _db_sf="${_db_fl%%:*}"
            local _db_sl="${_db_fl##*:}"
            local _db_sfn="${funcstack[_db_i]}"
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
                *)
                    # Default to step safety
                    _db_stepping=1
                    _db_step_depth=0
                    break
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

# Hook the trap in Zsh
TRAPDEBUG() {
    _db_trap "$1"
}
