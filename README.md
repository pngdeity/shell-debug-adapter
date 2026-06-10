# BASH/ZSH Debug Adapter

A lightweight, zero-dependency, Debug Adapter Protocol (DAP) server for BASH and Zsh shell scripting. Written in Go utilizing `google/go-dap`.

Unlike traditional debuggers (like `bashdb` or `zshdb`) that require strict version matching and re-compiling of the shell interpreter, this adapter implements a **Custom Prelude Injector** strategy. It utilizes standard shell properties (`trap DEBUG` and `shopt -s extdebug`) to support debugging across all modern versions of BASH (4.0+) and Zsh (4.3+).

---

## Features

- **Breakpoints**: Verify and break on arbitrary lines.
- **Stepping**:
  - *Step Into* (`stepIn`)
  - *Step Over* (`next`)
  - *Step Out* (`stepOut`)
- **Call Stack Reconstruction**: Displays nested function calls and source locations.
- **Variable Inspection**: View and inspect **Local** and **Global** variables.
- **Subprocess Isolation**: Debugger communication happens via named pipes, preserving your script's standard inputs and outputs.


---

## Modes of Operation

The adapter can be run in two modes, configurable via the `mode` parameter in your client launch configurations:

### 1. `prelude` (Default)
*   **Description**: Uses a custom-injected shell hook file (`prelude/bash.sh` or `prelude/zsh.sh`).
*   **Pros**: Zero-dependency; works on any machine with BASH/Zsh out-of-the-box.
*   **Cons**: Read-only variables; cannot execute arbitrary evaluation commands inside the script scope.

### 2. `bashdb`
*   **Description**: Automatically wraps and drives an external `bashdb` debugger installation using its machine-readable annotation interface.
*   **Pros**: Full GDB-like capabilities; supports runtime variable writes (modifying script state) and arbitrary shell code execution (via the debug console REPL).
*   **Cons**: Requires `bashdb` to be pre-installed and matched to the version of your `bash` shell.

---

## Installation & Compilation

Ensure you have Go installed (Go 1.20+ recommended).

1. Clone or navigate to the repository.
2. Build the executable:
   ```bash
   go build -o shell-debug-adapter
   ```

---

## Editor Configuration

### 1. Visual Studio Code

Create a launch configuration in your project's `.vscode/launch.json`. You can hook this executable via a generic DAP launcher (or build a simple wrapper extension):

```json
{
  "version": "0.2.0",
  "configurations": [
    {
      "type": "shell-debug",
      "request": "launch",
      "name": "Debug Current Script",
      "program": "${file}",
      "args": [],
      "shellType": "bash", // or "zsh"
      "mode": "prelude",   // "prelude" (default) or "bashdb"
      "stopOnEntry": true
    }
  ]
}
```

*Note: For VS Code to launch the adapter directly, you can point your debug configuration settings to run `shell-debug-adapter` on stdio.*

### 2. Neovim (`nvim-dap`)

You can easily register this debug adapter in your `init.lua` or Neovim DAP configuration:

```lua
local dap = require('dap')

-- Register the adapter
dap.adapters.shell = {
  type = 'executable',
  command = '/path/to/shell-debug-adapter', -- absolute path to the compiled binary
  args = {}
}

-- Configurations for bash and zsh
dap.configurations.sh = {
  {
    type = 'shell',
    request = 'launch',
    name = 'Launch Current File (BASH)',
    program = '${file}',
    shellType = 'bash',
    args = {},
  },
  {
    type = 'shell',
    request = 'launch',
    name = 'Launch Current File (ZSH)',
    program = '${file}',
    shellType = 'zsh',
    args = {},
  }
}
```

---

## How It Works

1. **Host Spawning**: When a `launch` request is received, the Go adapter creates a temporary directory with two UNIX named pipes (FIFOs) and a breakpoints lookup file.
2. **Prelude Injection**: The Go adapter spawns the shell process, prepending a `prelude/bash.sh` or `prelude/zsh.sh` debugger harness:
   ```bash
   bash -c "source prelude/bash.sh; source user_script.sh"
   ```
3. **Execution Control**: The trap handler blocks on reads from the input named pipe. Stepping and continues are sent as commands, and state metadata is returned via the output named pipe.
