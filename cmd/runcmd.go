package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Tnsor-Labs/brokoli/models"
)

var runCmd = &cobra.Command{
	Use:   "run <pipeline>",
	Short: "Trigger a pipeline run and wait for completion",
	Long: `Triggers a pipeline run and waits for it to end.

Name the pipeline by its pipeline_id, such as hello-world, or by its id.

With --follow, prints the run's log lines as they arrive. Without it, prints
the run's status every 2 seconds.

Authentication is read from ~/.brokoli/config.json (set via brokoli login)
or overridden with --server and --api-key flags.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true // the command line is right from here on
		pipeline := args[0]
		serverURL, apiToken := resolveAuth(cmd)
		timeout, _ := cmd.Flags().GetInt("timeout")
		follow, _ := cmd.Flags().GetBool("follow")

		var run runResponse
		err := callRun(cmd.Context(), http.MethodPost, serverURL, apiToken, "/api/pipelines/"+url.PathEscape(pipeline)+"/run", &run)
		if err != nil {
			return fmt.Errorf("trigger run: %w", err)
		}
		fmt.Printf("Run started: %s (status: %s)\n", run.ID, run.Status)

		ctx, cancel := context.WithTimeoutCause(cmd.Context(), time.Duration(timeout)*time.Second,
			fmt.Errorf("no result after %ds", timeout))
		defer cancel()
		return waitForRun(ctx, os.Stdout, serverURL, apiToken, run.ID, follow)
	},
}

// runPollInterval is how often a wait asks for the run. A var for tests.
var runPollInterval = 2 * time.Second

type runResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// callRun sends one request about a run and decodes the answer into out.
func callRun(ctx context.Context, method, serverURL, token, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, serverURL+path, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	//netguard:allow client-side CLI call to the user's configured Brokoli server
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return &runCallError{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// runCallError is an answer that refuses the request.
type runCallError struct {
	status int
	body   string
}

func (e *runCallError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.status, e.body) }

// waitForRun reports a run until it ends, and returns an error unless it
// succeeded. With follow it prints the run's log, otherwise its status. A
// poll that cannot reach the server is tried again, and so is a 404, since
// the run's row can appear just after the trigger answers. Any other refusal
// ends the wait.
func waitForRun(ctx context.Context, out io.Writer, serverURL, token, runID string, follow bool) error {
	path := "/api/runs/" + url.PathEscape(runID)
	// Lines come sorted by time, so one from another worker can land before
	// lines already printed.
	printed := map[logLineKey]bool{}
	for {
		var run runResponse
		err := callRun(ctx, http.MethodGet, serverURL, token, path, &run)
		if refused, ok := errors.AsType[*runCallError](err); ok && refused.status < 500 && refused.status != http.StatusNotFound {
			return fmt.Errorf("read run %s: %w", runID, err)
		}
		// The log is read after the status, so a run that has ended has
		// its last lines printed.
		if err == nil && follow {
			var lines []models.LogEntry
			if err := callRun(ctx, http.MethodGet, serverURL, token, path+"/logs", &lines); err == nil {
				for _, line := range lines {
					key := logLineKey{line.Timestamp.UnixNano(), line.NodeID, line.Message}
					if !printed[key] {
						printed[key] = true
						printLogLine(out, line)
					}
				}
			}
		} else if err == nil {
			fmt.Fprintf(out, "  %s\n", run.Status)
		}
		if err == nil {
			switch run.Status {
			case "success":
				fmt.Fprintln(out, "Run completed successfully")
				return nil
			case "failed":
				return fmt.Errorf("run failed: %s", run.Error)
			case "cancelled":
				return errors.New("run was cancelled")
			case "blocked":
				return fmt.Errorf("run blocked: %s", run.Error)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting for run %s: %w", runID, context.Cause(ctx))
		case <-time.After(runPollInterval):
		}
	}
}

type logLineKey struct {
	at            int64
	node, message string
}

func printLogLine(out io.Writer, line models.LogEntry) {
	where := ""
	if line.NodeID != "" {
		where = "[" + line.NodeID + "] "
	}
	fmt.Fprintf(out, "  %s %-7s %s%s\n", line.Timestamp.Local().Format(time.TimeOnly), line.Level, where, line.Message)
}

func init() {
	runCmd.Flags().String("server", "http://localhost:8080", "Brokoli server URL")
	runCmd.Flags().String("api-key", "", "API key for authentication")
	runCmd.Flags().Int("timeout", 300, "Timeout in seconds")
	runCmd.Flags().BoolP("follow", "f", false, "Print the run's log as it arrives")
	rootCmd.AddCommand(runCmd)
}
