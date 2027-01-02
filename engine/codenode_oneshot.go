package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/codeexec"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/proctree"
)

// oneShotScript is a Python script that gets an interpreter of its own, where
// the warm pool is off (BROKOLI_CODE_POOL=0) or not available (Windows).
type oneShotScript struct {
	source     string
	config     map[string]any
	params     map[string]string
	taskParams map[string]any
	timeoutSec int

	// The input: a few rows as a CodeNodeInput in stdin, or a file of NDJSON
	// that is moved into the script's folder. Neither for no input.
	stdin []byte
	input codeInput
}

// run runs the script. What it printed on stderr is in the result also when it
// fails. The caller removes the output file.
func (s *oneShotScript) run(parent context.Context) (*codeStreamResult, error) {
	res := &codeStreamResult{}
	dir, err := newUserCodeDir(parent, "brokoli-code-")
	if err != nil {
		return res, err
	}
	defer dir.remove() // the output is claimed out of it
	limits := codeexec.Resolve(s.config)
	ctx, cancel := context.WithTimeout(parent, time.Duration(s.timeoutSec)*time.Second)
	defer cancel()
	cmd, err := s.command(ctx, dir, limits)
	if err != nil {
		return res, err
	}
	printed := newScriptPrinted(parent)
	lines := newScriptStdout(printed)
	if res.stdout, res.stderr, err = runScript(ctx, cmd, limits, s.timeoutSec, lines, printed); err == nil {
		err = res.claim(dir)
	}
	if err != nil || res.outputPath != "" { // the last line is not the result
		lines.release()
	}
	return res, err
}

// The files a script writes in its folder.
const (
	scriptOutputFile  = "out.ndjson"
	scriptColumnsFile = "columns.json"
	scriptTableFile   = "out.arrow"
)

// command writes what the script needs into dir, hands dir over to the user it
// runs as, and prepares its interpreter.
//
// The wrapper (ADR-029) runs the script, which is a file of its own, so a
// traceback has the script's own line numbers.
func (s *oneShotScript) command(ctx context.Context, dir *userCodeDir, limits codeexec.Limits) (*exec.Cmd, error) {
	wrapper, err := dir.wrapper()
	if err != nil {
		return nil, fmt.Errorf("materialize code wrapper: %w", err)
	}
	scriptFile := dir.join("script.py")
	if err := os.WriteFile(scriptFile, []byte(s.source), 0o600); err != nil {
		return nil, fmt.Errorf("write script file: %w", err)
	}
	config, err := json.Marshal(s.config)
	if err != nil {
		return nil, fmt.Errorf("encode the node's settings: %w", err)
	}
	params, err := json.Marshal(s.params)
	if err != nil {
		return nil, fmt.Errorf("encode the run's params: %w", err)
	}

	interpreter := "python3"
	if path, ok := s.config["python_path"].(string); ok && path != "" {
		interpreter = path
	}
	cmd := exec.CommandContext(ctx, interpreter, wrapper) // #nosec G204 -- a code node exists to run its author's code, and python_path grants nothing that the script does not have
	// WorkerEnv and not os.Environ: the server's environment holds its database
	// URL, signing secret and encryption key, and this is the code of whoever
	// writes a pipeline. BROKOLI_CODE_PASS_ENV names what may pass.
	cmd.Env = append(codeexec.WorkerEnv(),
		"BROKED_SCRIPT="+scriptFile,
		"BROKED_CONFIG="+string(config),
		"BROKED_PARAMS="+string(params),
		// Never merged into the params above (see models.Pipeline.Parameters).
		"BROKED_TASK_PARAMS="+string(marshalTaskParams(s.taskParams)),
		"BROKED_OUTPUT_NDJSON="+dir.join(scriptOutputFile),
		"BROKED_OUTPUT_COLUMNS="+dir.join(scriptColumnsFile),
		"BROKED_OUTPUT_TABLE="+dir.join(scriptTableFile),
		"BROKED_INPUT_AS="+s.input.as,
		"PYTHONUNBUFFERED=1", // what it prints is in the log while it runs
	)
	cmd.Env = append(cmd.Env, limits.Env()...)
	cmd.Stdin = bytes.NewReader(s.stdin)
	if err := s.input.moveInto(dir); err != nil {
		return nil, err
	}
	if s.input.arrow {
		cmd.Env = append(cmd.Env, "BROKED_INPUT_TABLE="+s.input.path)
	} else if s.input.path != "" {
		cmd.Env = append(cmd.Env, "BROKED_INPUT_NDJSON="+s.input.path)
		if len(s.input.columns) > 0 {
			columns, err := json.Marshal(s.input.columns)
			if err != nil {
				return nil, fmt.Errorf("encode the input's columns: %w", err)
			}
			cmd.Env = append(cmd.Env, "BROKED_INPUT_COLUMNS="+string(columns))
		}
	}
	if err := dir.handOver(); err != nil {
		return nil, err
	}
	dir.prepare(cmd)
	return cmd, nil
}

// claim takes the script's output out of its folder. The folder is the
// script's by now (see userCodeDir), so what is in it is checked. A script that
// returned no rows has written no file.
func (res *codeStreamResult) claim(dir *userCodeDir) error {
	if _, err := os.Lstat(dir.join(scriptTableFile)); err == nil {
		path, err := dir.claim(scriptTableFile)
		if err != nil {
			return fmt.Errorf("read code output: %w", err)
		}
		res.outputPath, res.table = path, true
		return nil
	}
	if _, err := os.Lstat(dir.join(scriptOutputFile)); err != nil {
		return nil
	}
	path, err := dir.claim(scriptOutputFile)
	if err != nil {
		return fmt.Errorf("read code output: %w", err)
	}
	res.outputPath = path
	if _, err := os.Lstat(dir.join(scriptColumnsFile)); err != nil {
		return nil
	}
	if path, err = dir.claim(scriptColumnsFile); err != nil {
		return nil // the rows have the names, in no order
	}
	defer os.Remove(path)
	encoded, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil
	}
	var columns []string
	if json.Unmarshal(encoded, &columns) == nil {
		res.columns = columns
	}
	return nil
}

// runScript runs the interpreter of a script that has a process of its own, and
// returns its standard output and the end of what it printed on stderr. The
// lines go to lines and printed while it runs. ctx carries the script's timeout.
func runScript(ctx context.Context, cmd *exec.Cmd, limits codeexec.Limits, timeoutSec int, lines *scriptStdout, printed *scriptPrinted) (stdout []byte, stderr string, err error) {
	var out bytes.Buffer
	errLines := &lineWriter{emit: func(line string) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#PROGRESS:") {
			printed.keep(models.LogLevelWarning, line)
		}
	}}
	cmd.Stdout, cmd.Stderr = io.MultiWriter(&out, lines), errLines
	proctree.StopGently(cmd, childGrace)
	err = proctree.Run(cmd)
	lines.flush()
	errLines.flush()
	stderr = printed.String()
	if err == nil {
		return out.Bytes(), stderr, nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, stderr, fmt.Errorf("script timed out after %ds", timeoutSec)
	}
	if ctx.Err() == nil {
		if breach := limitBreachError(err, stderr, limits); breach != nil {
			return nil, stderr, breach
		}
	}
	return nil, stderr, fmt.Errorf("script failed: %w\nstderr: %s", err, stderr)
}

// dataset reads the output into memory and removes its file.
func (res *codeStreamResult) dataset() (*common.DataSet, error) {
	if res.outputPath == "" {
		ds, err := parseCodeOutput(res.stdout)
		if err != nil {
			return nil, fmt.Errorf("%w\nstdout: %s", err, res.stdout)
		}
		return ds, nil
	}
	defer os.Remove(res.outputPath)
	if res.table {
		return res.head(math.MaxInt)
	}
	ds, err := ReadNDJSON(res.outputPath)
	if err != nil {
		return nil, fmt.Errorf("read code output: %w", err)
	}
	if len(res.columns) > 0 {
		ds.Columns = res.columns
	}
	return ds, nil
}
