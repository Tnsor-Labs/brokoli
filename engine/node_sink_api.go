package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
)

// ── Sink API ────────────────────────────────────────────────

// apiSinkConfig is everything runSinkAPI needs from a node, resolved once so
// the materialising and streamed paths cannot disagree about what a node
// meant.
type apiSinkConfig struct {
	url          string
	method       string
	headers      map[string]string
	batchSize    int
	authUser     string
	authPass     string
	bodyTemplate any // nil = send the rows array directly
}

// sinkRowsPlaceholder is the string value a sink_api body_template uses to mark
// where the batch's rows go. A string value exactly equal to it is replaced by
// the rows array; e.g. {"records":"{{rows}}"} sends {"records":[...rows...]}.
const sinkRowsPlaceholder = "{{rows}}"

// substituteSinkRows deep-copies a body template, replacing any string value
// exactly equal to sinkRowsPlaceholder with rows. Other values are unchanged.
func substituteSinkRows(tmpl any, rows any) any {
	switch v := tmpl.(type) {
	case string:
		if v == sinkRowsPlaceholder {
			return rows
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			out[k] = substituteSinkRows(val, rows)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, val := range v {
			out[i] = substituteSinkRows(val, rows)
		}
		return out
	default:
		return v
	}
}

// templateReferencesRows reports whether a body template uses the rows
// placeholder anywhere. A template that does not would drop every row, which
// validation refuses rather than letting it happen silently.
func templateReferencesRows(tmpl any) bool {
	switch v := tmpl.(type) {
	case string:
		return v == sinkRowsPlaceholder
	case map[string]any:
		for _, val := range v {
			if templateReferencesRows(val) {
				return true
			}
		}
	case []any:
		if slices.ContainsFunc(v, templateReferencesRows) {
			return true
		}
	}
	return false
}

func apiSinkConfigFrom(node models.Node) (apiSinkConfig, error) {
	cfg := apiSinkConfig{batchSize: 100, method: "POST"}
	cfg.url, _ = node.Config["url"].(string)
	if cfg.url == "" {
		return cfg, fmt.Errorf("sink_api node requires 'url' config")
	}
	if m, _ := node.Config["method"].(string); m != "" {
		cfg.method = m
	}
	if bs, ok := node.Config["batch_size"].(float64); ok && bs > 0 {
		cfg.batchSize = int(bs)
	}
	cfg.headers = map[string]string{"Content-Type": "application/json"}
	if h, ok := node.Config["headers"].(map[string]any); ok {
		for k, v := range h {
			if sv, ok := v.(string); ok {
				cfg.headers[k] = sv
			}
		}
	}
	cfg.authUser, _ = node.Config["auth_user"].(string)
	cfg.authPass, _ = node.Config["auth_password"].(string)
	cfg.bodyTemplate = node.Config["body_template"]
	return cfg, nil
}

// sendAPIBatches posts rows in batches, pulling them from next until it
// returns io.EOF. Both sink_api paths go through here: the difference between
// them is only where the rows come from, and sharing the sender is what keeps
// a streamed run and a materialising one sending the same requests.
//
// totalBatches is 0 when the count is not known in advance, which is the
// streamed case -- the log then counts batches as it goes rather than claiming
// a denominator it cannot have.
// sendAPIBatches sends under ctx, the attempt's context, so a timed-out
// or cancelled attempt sends no further batches. It used the run's
// context, which a timeout never reaches: after the node had timed out
// and failed, the loop went on sending for as long as the run lasted.
func (r *Runner) sendAPIBatches(ctx context.Context, node models.Node, cfg apiSinkConfig, totalBatches int, next func() (*common.DataSet, error)) (int, int, error) {
	// sink_api's URL is arbitrary pipeline-editor-supplied config, so it must
	// use the same operator-configured outbound policy as every other
	// pipeline-triggered request. Previously this had no SSRF protection.
	client := netguard.Outbound().Client(30 * time.Second)
	totalSent, batchNum := 0, 0

	for {
		if ctx.Err() != nil {
			return totalSent, batchNum, fmt.Errorf("cancelled")
		}
		batch, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return totalSent, batchNum, err
		}
		if batch == nil || len(batch.Rows) == 0 {
			continue
		}
		batchNum++

		// With a body_template, the batch's rows are substituted into it (at
		// the {{rows}} placeholder) and that is the request body; without one,
		// the rows array is the body, as before.
		var body any = batch.Rows
		if cfg.bodyTemplate != nil {
			body = substituteSinkRows(cfg.bodyTemplate, batch.Rows)
		}
		payload, err := json.Marshal(body)
		if err != nil {
			return totalSent, batchNum, fmt.Errorf("marshal batch %d: %w", batchNum, err)
		}

		req, err := http.NewRequestWithContext(ctx, cfg.method, cfg.url, strings.NewReader(string(payload)))
		if err != nil {
			return totalSent, batchNum, fmt.Errorf("create request: %w", err)
		}
		for k, v := range cfg.headers {
			req.Header.Set(k, v)
		}
		if cfg.authUser != "" {
			req.SetBasicAuth(cfg.authUser, cfg.authPass)
		}

		resp, err := client.Do(req)
		if err != nil {
			return totalSent, batchNum, fmt.Errorf("batch %d%s failed: %w", batchNum, ofTotal(totalBatches), err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return totalSent, batchNum, fmt.Errorf("batch %d%s: HTTP %d", batchNum, ofTotal(totalBatches), resp.StatusCode)
		}

		totalSent += len(batch.Rows)
		r.log(node.ID, models.LogLevelInfo, "Batch %d%s sent: %d rows (HTTP %d)",
			batchNum, ofTotal(totalBatches), len(batch.Rows), resp.StatusCode)
	}
	return totalSent, batchNum, nil
}

// ofTotal renders the "/N" half of "batch 3/7", or nothing when the total is
// not known ahead of time.
func ofTotal(total int) string {
	if total <= 0 {
		return ""
	}
	return fmt.Sprintf("/%d", total)
}

func (r *Runner) runSinkAPI(ctx context.Context, node models.Node, input *common.DataSet) (*common.DataSet, error) {
	if input == nil {
		return nil, fmt.Errorf("sink_api node requires input data")
	}
	cfg, err := apiSinkConfigFrom(node)
	if err != nil {
		return nil, err
	}

	totalBatches := (len(input.Rows) + cfg.batchSize - 1) / cfg.batchSize
	i := 0
	next := func() (*common.DataSet, error) {
		if i >= len(input.Rows) {
			return nil, io.EOF
		}
		end := min(i+cfg.batchSize, len(input.Rows))
		batch := &common.DataSet{Columns: input.Columns, Rows: input.Rows[i:end]}
		i = end
		return batch, nil
	}

	totalSent, batches, err := r.sendAPIBatches(ctx, node, cfg, totalBatches, next)
	if err != nil {
		return nil, err
	}
	r.log(node.ID, models.LogLevelInfo, "API sink complete: %d rows sent in %d batches to %s", totalSent, batches, cfg.url)
	return nil, nil
}
