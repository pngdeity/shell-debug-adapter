package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/google/go-dap"
)

type Variable struct {
	Name  string
	Value string
	Type  string
	Local bool
}

type StackFrame struct {
	ID     int
	Name   string
	Source string
	Line   int
}

type Adapter struct {
	clientReader *bufio.Reader
	clientWriter io.Writer
	writerMu     sync.Mutex

	seqMutex  sync.Mutex
	nextSeqNo int

	mu          sync.Mutex
	tmpDir      string
	pipeInPath  string
	pipeOutPath string
	bpFilePath  string
	breakpoints map[string][]int

	cmd          *exec.Cmd
	pipeInWriter io.WriteCloser
	pipeOutScan  *bufio.Scanner

	stoppedChan chan struct{}
	stepChan    chan string
	varsQuery   chan chan []Variable

	stackFrames []StackFrame
	variables   []Variable

	shellType string // "bash" or "zsh"
	mode      string // "prelude" or "bashdb"

	bashdbStdin  io.WriteCloser
	bashdbStdout io.ReadCloser
	bashdbMu     sync.Mutex
}

type LaunchArguments struct {
	Program     string   `json:"program"`
	Args        []string `json:"args"`
	ShellType   string   `json:"shellType"` // "bash" or "zsh"
	Mode        string   `json:"mode"`      // "prelude" or "bashdb"
	StopOnEntry bool     `json:"stopOnEntry"`
}

func NewAdapter(reader io.Reader, writer io.Writer) *Adapter {
	return &Adapter{
		clientReader: bufio.NewReader(reader),
		clientWriter: writer,
		breakpoints:  make(map[string][]int),
		stoppedChan:  make(chan struct{}, 1),
		stepChan:     make(chan string),
		varsQuery:    make(chan chan []Variable),
	}
}

func (a *Adapter) nextSeq() int {
	a.seqMutex.Lock()
	defer a.seqMutex.Unlock()
	a.nextSeqNo++
	return a.nextSeqNo
}

func (a *Adapter) Start(ctx context.Context) error {
	defer a.cleanup()

	for {
		msg, err := dap.ReadProtocolMessage(a.clientReader)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}

		a.handleMessage(ctx, msg)
	}
}

func (a *Adapter) cleanup() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.cmd != nil && a.cmd.Process != nil {
		a.cmd.Process.Kill()
	}
	if a.pipeInWriter != nil {
		a.pipeInWriter.Close()
	}
	if a.bashdbStdin != nil {
		a.bashdbStdin.Close()
	}
	if a.tmpDir != "" {
		os.RemoveAll(a.tmpDir)
	}
}

func (a *Adapter) handleMessage(ctx context.Context, msg dap.Message) {
	switch request := msg.(type) {
	case *dap.InitializeRequest:
		response := &dap.InitializeResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "initialize",
			},
			Body: dap.Capabilities{
				SupportsConfigurationDoneRequest: true,
			},
		}
		a.send(response)

	case *dap.LaunchRequest:
		var args LaunchArguments
		if err := json.Unmarshal(request.Arguments, &args); err != nil {
			a.sendError(request.Seq, "launch", "Invalid launch arguments")
			return
		}

		if args.ShellType == "" {
			if strings.HasSuffix(args.Program, ".zsh") {
				args.ShellType = "zsh"
			} else {
				args.ShellType = "bash"
			}
		}
		a.shellType = args.ShellType
		a.mode = args.Mode
		if a.mode == "" {
			a.mode = "prelude"
		}

		if err := a.launchTarget(ctx, args); err != nil {
			a.sendError(request.Seq, "launch", fmt.Sprintf("Failed to launch target: %v", err))
			return
		}

		response := &dap.LaunchResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "launch",
			},
		}
		a.send(response)

	case *dap.SetBreakpointsRequest:
		lines := []int{}
		for _, bp := range request.Arguments.Breakpoints {
			lines = append(lines, bp.Line)
		}

		a.mu.Lock()
		oldLines := a.breakpoints[request.Arguments.Source.Path]
		a.breakpoints[request.Arguments.Source.Path] = lines
		a.mu.Unlock()

		if a.mode == "bashdb" {
			// If bashdb is active, we write breakpoint commands dynamically
			if a.bashdbStdin != nil {
				for _, line := range oldLines {
					_, _ = a.writeBashdbCommand(fmt.Sprintf("clear %s:%d", request.Arguments.Source.Path, line))
				}
				for _, line := range lines {
					_, _ = a.writeBashdbCommand(fmt.Sprintf("break %s:%d", request.Arguments.Source.Path, line))
				}
			}
		} else {
			_ = a.updateBreakpointsFile()
		}

		// Acknowledge breakpoints
		var bps []dap.Breakpoint
		for _, line := range lines {
			bps = append(bps, dap.Breakpoint{
				Verified: true,
				Line:     line,
			})
		}

		response := &dap.SetBreakpointsResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "setBreakpoints",
			},
			Body: dap.SetBreakpointsResponseBody{
				Breakpoints: bps,
			},
		}
		a.send(response)

	case *dap.ConfigurationDoneRequest:
		// Target runs until stopped or end
		response := &dap.ConfigurationDoneResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "configurationDone",
			},
		}
		a.send(response)

		if a.mode != "bashdb" {
			// Send initial CONT command to start execution
			go func() {
				a.stepChan <- "CONT"
			}()
		}

	case *dap.ThreadsRequest:
		response := &dap.ThreadsResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "threads",
			},
			Body: dap.ThreadsResponseBody{
				Threads: []dap.Thread{
					{
						Id:   1,
						Name: "Main Thread",
					},
				},
			},
		}
		a.send(response)

	case *dap.StackTraceRequest:
		var frames []dap.StackFrame
		a.mu.Lock()
		for _, f := range a.stackFrames {
			frames = append(frames, dap.StackFrame{
				Id:   f.ID,
				Name: f.Name,
				Source: &dap.Source{
					Name: filepath.Base(f.Source),
					Path: f.Source,
				},
				Line:   f.Line,
				Column: 1,
			})
		}
		a.mu.Unlock()

		response := &dap.StackTraceResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "stackTrace",
			},
			Body: dap.StackTraceResponseBody{
				StackFrames: frames,
				TotalFrames: len(frames),
			},
		}
		a.send(response)

	case *dap.ScopesRequest:
		response := &dap.ScopesResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "scopes",
			},
			Body: dap.ScopesResponseBody{
				Scopes: []dap.Scope{
					{
						Name:               "Local",
						VariablesReference: 1000,
						Expensive:          false,
					},
					{
						Name:               "Global",
						VariablesReference: 2000,
						Expensive:          false,
					},
				},
			},
		}
		a.send(response)

	case *dap.VariablesRequest:
		var dapVars []dap.Variable
		isLocalRequest := request.Arguments.VariablesReference == 1000

		if a.mode == "bashdb" {
			if isLocalRequest {
				lines, err := a.writeBashdbCommand("info locals")
				if err != nil {
					a.sendError(request.Seq, "variables", fmt.Sprintf("Failed to query variables: %v", err))
					return
				}
				vars := parseBashdbVariables(lines, true)
				for _, v := range vars {
					dapVars = append(dapVars, dap.Variable{
						Name:  v.Name,
						Value: v.Value,
						Type:  v.Type,
					})
				}
			}
		} else {
			vars := a.getVariablesSync()
			for _, v := range vars {
				if v.Local == isLocalRequest {
					dapVars = append(dapVars, dap.Variable{
						Name:  v.Name,
						Value: v.Value,
						Type:  v.Type,
					})
				}
			}
		}

		response := &dap.VariablesResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "variables",
			},
			Body: dap.VariablesResponseBody{
				Variables: dapVars,
			},
		}
		a.send(response)

	case *dap.ContinueRequest:
		if a.mode == "bashdb" {
			response := &dap.ContinueResponse{
				Response: dap.Response{
					ProtocolMessage: dap.ProtocolMessage{
						Seq:  a.nextSeq(),
						Type: "response",
					},
					RequestSeq: request.Seq,
					Success:    true,
					Command:    "continue",
				},
				Body: dap.ContinueResponseBody{
					AllThreadsContinued: true,
				},
			}
			a.send(response)

			go func() {
				lines, err := a.writeBashdbCommand("continue")
				if err == nil {
					a.handleBashdbStopped(lines)
				}
			}()
			return
		}

		a.stepChan <- "CONT"
		response := &dap.ContinueResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "continue",
			},
			Body: dap.ContinueResponseBody{
				AllThreadsContinued: true,
			},
		}
		a.send(response)

	case *dap.NextRequest:
		if a.mode == "bashdb" {
			response := &dap.NextResponse{
				Response: dap.Response{
					ProtocolMessage: dap.ProtocolMessage{
						Seq:  a.nextSeq(),
						Type: "response",
					},
					RequestSeq: request.Seq,
					Success:    true,
					Command:    "next",
				},
			}
			a.send(response)

			go func() {
				lines, err := a.writeBashdbCommand("next")
				if err == nil {
					a.handleBashdbStopped(lines)
				}
			}()
			return
		}

		a.stepChan <- "STEP_OVER"
		response := &dap.NextResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "next",
			},
		}
		a.send(response)

	case *dap.StepInRequest:
		if a.mode == "bashdb" {
			response := &dap.StepInResponse{
				Response: dap.Response{
					ProtocolMessage: dap.ProtocolMessage{
						Seq:  a.nextSeq(),
						Type: "response",
					},
					RequestSeq: request.Seq,
					Success:    true,
					Command:    "stepIn",
				},
			}
			a.send(response)

			go func() {
				lines, err := a.writeBashdbCommand("step")
				if err == nil {
					a.handleBashdbStopped(lines)
				}
			}()
			return
		}

		a.stepChan <- "STEP"
		response := &dap.StepInResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "stepIn",
			},
		}
		a.send(response)

	case *dap.StepOutRequest:
		if a.mode == "bashdb" {
			response := &dap.StepOutResponse{
				Response: dap.Response{
					ProtocolMessage: dap.ProtocolMessage{
						Seq:  a.nextSeq(),
						Type: "response",
					},
					RequestSeq: request.Seq,
					Success:    true,
					Command:    "stepOut",
				},
			}
			a.send(response)

			go func() {
				lines, err := a.writeBashdbCommand("finish")
				if err == nil {
					a.handleBashdbStopped(lines)
				}
			}()
			return
		}

		a.stepChan <- "STEP_OUT"
		response := &dap.StepOutResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "stepOut",
			},
		}
		a.send(response)

	case *dap.DisconnectRequest:
		a.cleanup()
		response := &dap.DisconnectResponse{
			Response: dap.Response{
				ProtocolMessage: dap.ProtocolMessage{
					Seq:  a.nextSeq(),
					Type: "response",
				},
				RequestSeq: request.Seq,
				Success:    true,
				Command:    "disconnect",
			},
		}
		a.send(response)
	}
}

func (a *Adapter) launchTarget(ctx context.Context, args LaunchArguments) error {
	tmpDir, err := os.MkdirTemp("", "shell-debug-*")
	if err != nil {
		return err
	}
	a.tmpDir = tmpDir

	if a.mode == "bashdb" {
		cmd := exec.Command("bashdb", "--annotation", "2", "--quiet", "--", args.Program)
		cmd.Args = append(cmd.Args, args.Args...)

		var err error
		a.bashdbStdin, err = cmd.StdinPipe()
		if err != nil {
			return err
		}
		a.bashdbStdout, err = cmd.StdoutPipe()
		if err != nil {
			return err
		}

		cmd.Stderr = os.Stderr

		if err := cmd.Start(); err != nil {
			return err
		}
		a.cmd = cmd

		// Spawn process monitor to reap process and notify client on exit
		go func() {
			err := cmd.Wait()
			exitCode := 0
			if err != nil {
				if exitError, ok := err.(*exec.ExitError); ok {
					exitCode = exitError.ExitCode()
				}
			}
			a.send(&dap.ExitedEvent{
				Event: dap.Event{
					ProtocolMessage: dap.ProtocolMessage{
						Seq:  a.nextSeq(),
						Type: "event",
					},
					Event: "exited",
				},
				Body: dap.ExitedEventBody{
					ExitCode: exitCode,
				},
			})
			a.send(&dap.TerminatedEvent{
				Event: dap.Event{
					ProtocolMessage: dap.ProtocolMessage{
						Seq:  a.nextSeq(),
						Type: "event",
					},
					Event: "terminated",
				},
			})
		}()

		// Wait for initial prompt and annotations
		lines, err := a.readUntilPrompt()
		if err != nil {
			return err
		}

		// Apply initial breakpoints
		a.mu.Lock()
		for file, lines := range a.breakpoints {
			for _, line := range lines {
				_, _ = a.writeBashdbCommand(fmt.Sprintf("break %s:%d", file, line))
			}
		}
		a.mu.Unlock()

		if args.StopOnEntry {
			a.handleBashdbStopped(lines)
		} else {
			go func() {
				lines, err := a.writeBashdbCommand("continue")
				if err == nil {
					a.handleBashdbStopped(lines)
				}
			}()
		}
		return nil
	}

	a.pipeInPath = filepath.Join(tmpDir, "pipe_in")
	a.pipeOutPath = filepath.Join(tmpDir, "pipe_out")
	a.bpFilePath = filepath.Join(tmpDir, "breakpoints.txt")

	if err := syscall.Mkfifo(a.pipeInPath, 0600); err != nil {
		return err
	}
	if err := syscall.Mkfifo(a.pipeOutPath, 0600); err != nil {
		return err
	}

	if err := a.updateBreakpointsFile(); err != nil {
		return err
	}

	execPath, err := os.Executable()
	if err != nil {
		return err
	}
	preludeDir := filepath.Join(filepath.Dir(execPath), "prelude")
	if _, err := os.Stat(preludeDir); os.IsNotExist(err) {
		preludeDir = "./prelude"
	}

	var cmd *exec.Cmd
	if a.shellType == "zsh" {
		preludePath := filepath.Join(preludeDir, "zsh.sh")
		cmd = exec.Command("zsh", "-c", fmt.Sprintf("source %s; source %s", preludePath, args.Program))
	} else {
		preludePath := filepath.Join(preludeDir, "bash.sh")
		cmd = exec.Command("bash", "-c", fmt.Sprintf("source %s; source %s", preludePath, args.Program))
	}

	cmd.Args = append(cmd.Args, args.Args...)
	cmd.Env = append(os.Environ(),
		"DEBUG_PIPE_IN="+a.pipeInPath,
		"DEBUG_PIPE_OUT="+a.pipeOutPath,
		"DEBUG_BREAKPOINTS_FILE="+a.bpFilePath,
	)

	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		return err
	}
	a.cmd = cmd

	go a.sessionLoop(ctx)

	return nil
}

func (a *Adapter) sessionLoop(ctx context.Context) {
	pipeIn, err := os.OpenFile(a.pipeInPath, os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	a.pipeInWriter = pipeIn

	pipeOut, err := os.OpenFile(a.pipeOutPath, os.O_RDONLY, 0600)
	if err != nil {
		return
	}
	defer pipeOut.Close()

	scanner := bufio.NewScanner(pipeOut)
	a.pipeOutScan = scanner

	doneChan := make(chan error, 1)
	go func() {
		doneChan <- a.cmd.Wait()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case err := <-doneChan:
			exitCode := 0
			if err != nil {
				if exitError, ok := err.(*exec.ExitError); ok {
					exitCode = exitError.ExitCode()
				}
			}
			a.send(&dap.ExitedEvent{
				Event: dap.Event{
					ProtocolMessage: dap.ProtocolMessage{
						Seq:  a.nextSeq(),
						Type: "event",
					},
					Event: "exited",
				},
				Body: dap.ExitedEventBody{
					ExitCode: exitCode,
				},
			})
			a.send(&dap.TerminatedEvent{
				Event: dap.Event{
					ProtocolMessage: dap.ProtocolMessage{
						Seq:  a.nextSeq(),
						Type: "event",
					},
					Event: "terminated",
				},
			})
			return

		default:
			if !scanner.Scan() {
				continue
			}
			line := scanner.Text()

			if strings.HasPrefix(line, "STOPPED:") {
				a.handleStopped(line)
			}
		}
	}
}

func (a *Adapter) handleStopped(line string) {
	parts := strings.Split(strings.TrimPrefix(line, "STOPPED:"), ";")
	var cmdVal string
	var stackStr string

	for _, p := range parts {
		kv := strings.SplitN(p, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "stack":
			stackStr = kv[1]
		case "cmd":
			cmdVal = kv[1]
		}
	}

	frames := parseStack(stackStr)
	a.mu.Lock()
	a.stackFrames = frames
	a.mu.Unlock()

	a.send(&dap.StoppedEvent{
		Event: dap.Event{
			ProtocolMessage: dap.ProtocolMessage{
				Seq:  a.nextSeq(),
				Type: "event",
			},
			Event: "stopped",
		},
		Body: dap.StoppedEventBody{
			Reason:            "breakpoint",
			Description:       fmt.Sprintf("Stopped at: %s", cmdVal),
			ThreadId:          1,
			PreserveFocusHint: false,
			AllThreadsStopped: true,
		},
	})

	for {
		select {
		case cmd := <-a.stepChan:
			fmt.Fprintln(a.pipeInWriter, cmd)
			return

		case replyChan := <-a.varsQuery:
			fmt.Fprintln(a.pipeInWriter, "VARS")

			var variables []Variable
			for a.pipeOutScan.Scan() {
				vLine := a.pipeOutScan.Text()
				if vLine == "END_VARS" {
					break
				}
				if parsed, ok := parseVariableLine(vLine); ok {
					variables = append(variables, parsed)
				}
			}
			replyChan <- variables
		}
	}
}

func (a *Adapter) handleBashdbStopped(lines []string) {
	var file string
	var lineNo int
	for _, line := range lines {
		if strings.HasPrefix(line, "##SOURCE ") {
			parts := strings.Split(strings.TrimPrefix(line, "##SOURCE "), ":")
			if len(parts) >= 2 {
				file = parts[0]
				lineNo, _ = strconv.Atoi(parts[1])
			}
		}
	}

	var exited bool
	for _, line := range lines {
		if strings.Contains(line, "Debugged program terminated") || strings.Contains(line, "exited with status") {
			exited = true
		}
	}

	if exited {
		return
	}

	stackLines, err := a.writeBashdbCommand("where")
	if err != nil {
		return
	}
	frames := parseBashdbStackTrace(stackLines)

	a.mu.Lock()
	a.stackFrames = frames
	a.mu.Unlock()

	a.send(&dap.StoppedEvent{
		Event: dap.Event{
			ProtocolMessage: dap.ProtocolMessage{
				Seq:  a.nextSeq(),
				Type: "event",
			},
			Event: "stopped",
		},
		Body: dap.StoppedEventBody{
			Reason:            "breakpoint",
			Description:       fmt.Sprintf("Stopped at %s:%d", filepath.Base(file), lineNo),
			ThreadId:          1,
			PreserveFocusHint: false,
			AllThreadsStopped: true,
		},
	})
}

func parseStack(stackStr string) []StackFrame {
	var frames []StackFrame
	if stackStr == "" {
		return frames
	}
	parts := strings.Split(stackStr, ",")
	id := 0
	for _, p := range parts {
		if p == "" {
			continue
		}
		sub := strings.Split(p, ":")
		if len(sub) < 3 {
			continue
		}
		fn := sub[0]
		lineNo, _ := strconv.Atoi(sub[len(sub)-1])
		file := strings.Join(sub[1:len(sub)-1], ":")

		frames = append(frames, StackFrame{
			ID:     id,
			Name:   fn,
			Source: file,
			Line:   lineNo,
		})
		id++
	}
	return frames
}

func parseVariableLine(line string) (Variable, bool) {
	parts := strings.SplitN(line, "|", 3)
	if len(parts) != 3 {
		return Variable{}, false
	}
	isLocal := parts[0] == "true"
	name := parts[1]
	decl := parts[2]

	var varType = "string"
	var val = ""

	eqIdx := strings.Index(decl, "=")
	if eqIdx != -1 {
		prefix := decl[:eqIdx]
		val = decl[eqIdx+1:]

		fields := strings.Fields(prefix)
		if len(fields) >= 2 {
			flags := fields[1]
			if strings.HasPrefix(flags, "-") {
				if strings.Contains(flags, "a") {
					varType = "array"
				} else if strings.Contains(flags, "A") {
					varType = "associative array"
				} else if strings.Contains(flags, "i") {
					varType = "integer"
				} else if strings.Contains(flags, "r") {
					varType = "readonly string"
				}
			}
		}
	}

	if (strings.HasPrefix(val, "\"") && strings.HasSuffix(val, "\"")) ||
		(strings.HasPrefix(val, "'") && strings.HasSuffix(val, "'")) {
		if len(val) >= 2 {
			val = val[1 : len(val)-1]
		}
	}

	return Variable{
		Name:  name,
		Value: val,
		Type:  varType,
		Local: isLocal,
	}, true
}

func parseBashdbStackTrace(lines []string) []StackFrame {
	var frames []StackFrame
	id := 0
	for _, line := range lines {
		fileIdx := strings.Index(line, "in file ")
		lineIdx := strings.Index(line, "at line ")
		if fileIdx != -1 && lineIdx != -1 && lineIdx > fileIdx {
			filePart := line[fileIdx+8 : lineIdx-1]
			filePart = strings.TrimSpace(filePart)
			filePart = strings.Trim(filePart, "`'")

			linePart := strings.TrimSpace(line[lineIdx+8:])
			lineNo, _ := strconv.Atoi(linePart)

			funcName := "main"
			if strings.HasPrefix(line, "##") {
				prefix := line[:fileIdx]
				fields := strings.Fields(prefix)
				if len(fields) >= 2 {
					funcName = fields[1]
					funcName = strings.TrimSuffix(funcName, "()")
				}
			}

			frames = append(frames, StackFrame{
				ID:     id,
				Name:   funcName,
				Source: filePart,
				Line:   lineNo,
			})
			id++
		}
	}
	return frames
}

func parseBashdbVariables(lines []string, local bool) []Variable {
	var variables []Variable
	for _, line := range lines {
		eqIdx := strings.Index(line, "=")
		if eqIdx != -1 {
			name := strings.TrimSpace(line[:eqIdx])
			val := strings.TrimSpace(line[eqIdx+1:])

			if strings.HasPrefix(name, "_") || strings.HasPrefix(name, "db_") {
				continue
			}

			if strings.HasPrefix(val, "\"") && strings.HasSuffix(val, "\"") {
				if len(val) >= 2 {
					val = val[1 : len(val)-1]
				}
			} else if strings.HasPrefix(val, "'") && strings.HasSuffix(val, "'") {
				if len(val) >= 2 {
					val = val[1 : len(val)-1]
				}
			}

			variables = append(variables, Variable{
				Name:  name,
				Value: val,
				Type:  "string",
				Local: local,
			})
		}
	}
	return variables
}

func (a *Adapter) getVariablesSync() []Variable {
	reply := make(chan []Variable, 1)
	a.varsQuery <- reply
	return <-reply
}

func (a *Adapter) updateBreakpointsFile() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.bpFilePath == "" {
		return nil
	}

	tmpFile, err := os.CreateTemp(a.tmpDir, "bp-*.txt")
	if err != nil {
		return err
	}
	defer os.Remove(tmpFile.Name())

	writer := bufio.NewWriter(tmpFile)
	for file, lines := range a.breakpoints {
		for _, line := range lines {
			fmt.Fprintf(writer, "%s:%d\n", file, line)
		}
	}
	writer.Flush()
	tmpFile.Close()

	return os.Rename(tmpFile.Name(), a.bpFilePath)
}

func (a *Adapter) writeBashdbCommand(cmd string) ([]string, error) {
	a.bashdbMu.Lock()
	defer a.bashdbMu.Unlock()

	if a.bashdbStdin == nil {
		return nil, fmt.Errorf("bashdb stdin is nil")
	}

	_, err := fmt.Fprintln(a.bashdbStdin, cmd)
	if err != nil {
		return nil, err
	}

	return a.readUntilPrompt()
}

func (a *Adapter) readUntilPrompt() ([]string, error) {
	var lines []string
	var currentLine strings.Builder
	buf := make([]byte, 1)
	for {
		_, err := a.bashdbStdout.Read(buf)
		if err != nil {
			if err == io.EOF {
				if currentLine.Len() > 0 {
					lines = append(lines, currentLine.String())
				}
				break
			}
			return nil, err
		}
		char := buf[0]
		currentLine.WriteByte(char)

		if char == '\n' {
			lines = append(lines, strings.TrimRight(currentLine.String(), "\r\n"))
			currentLine.Reset()
			continue
		}

		currStr := currentLine.String()
		if isBashdbPrompt(currStr) {
			lines = append(lines, currStr)
			break
		}
	}
	return lines, nil
}

func isBashdbPrompt(s string) bool {
	s = strings.TrimSpace(s)
	if s == "(bashdb)" {
		return true
	}
	if strings.HasPrefix(s, "bashdb<") && strings.HasSuffix(s, ">") {
		numStr := s[7 : len(s)-1]
		_, err := strconv.Atoi(numStr)
		return err == nil
	}
	return false
}

func (a *Adapter) send(msg dap.Message) {
	body, err := json.Marshal(msg)
	if err != nil {
		return
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))

	a.writerMu.Lock()
	defer a.writerMu.Unlock()
	_, _ = a.clientWriter.Write([]byte(header))
	_, _ = a.clientWriter.Write(body)
}

func (a *Adapter) sendError(seq int, command string, message string) {
	a.send(&dap.ErrorResponse{
		Response: dap.Response{
			ProtocolMessage: dap.ProtocolMessage{
				Seq:  a.nextSeq(),
				Type: "response",
			},
			RequestSeq: seq,
			Success:    false,
			Command:    command,
			Message:    message,
		},
	})
}
