package engine

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/store"
)

// ColumnProfile holds statistics for a single column.
type ColumnProfile struct {
	// Name is the column's name, or "<output>.<column>" for a step that names
	// its outputs, since two of them can have a column of one name.
	Name string `json:"name"`
	// Output is the output that the column is of, for such a step.
	Output       string   `json:"output,omitempty"`
	Type         string   `json:"type"`
	NullCount    int      `json:"null_count"`
	NullPct      float64  `json:"null_pct"`
	UniqueCount  int      `json:"unique_count"`
	UniquePct    float64  `json:"unique_pct"`
	MinVal       string   `json:"min_val,omitempty"`
	MaxVal       string   `json:"max_val,omitempty"`
	MeanVal      float64  `json:"mean_val,omitempty"`
	IsNumeric    bool     `json:"is_numeric"`
	SampleValues []string `json:"sample_values,omitempty"`
}

// DataProfile holds statistics for a complete dataset.
type DataProfile struct {
	RowCount    int             `json:"row_count"`
	ColumnCount int             `json:"column_count"`
	Columns     []ColumnProfile `json:"columns"`
	ProfilingMs int64           `json:"profiling_ms"`
}

// SchemaSnapshot captures the schema at a point in time.
type SchemaSnapshot struct {
	Columns []SchemaColumn `json:"columns"`
}

// SchemaColumn describes a single column in a schema snapshot.
type SchemaColumn struct {
	Name    string  `json:"name"`
	Type    string  `json:"type"`
	NullPct float64 `json:"null_pct"`
}

// ProfileDataSet computes a DataProfile from a DataSet.
func ProfileDataSet(ds *common.DataSet) *DataProfile {
	start := time.Now()

	if ds == nil || len(ds.Columns) == 0 {
		return &DataProfile{
			Columns:     []ColumnProfile{},
			ProfilingMs: time.Since(start).Milliseconds(),
		}
	}

	rowCount := len(ds.Rows)
	profiles := make([]ColumnProfile, len(ds.Columns))

	for i, col := range ds.Columns {
		profiles[i] = profileColumn(col, ds.Rows)
	}

	return &DataProfile{
		RowCount:    rowCount,
		ColumnCount: len(ds.Columns),
		Columns:     profiles,
		ProfilingMs: time.Since(start).Milliseconds(),
	}
}

func profileColumn(name string, rows []common.DataRow) ColumnProfile {
	p := ColumnProfile{Name: name}

	total := len(rows)
	if total == 0 {
		p.Type = "null"
		return p
	}

	uniqueSet := make(map[string]struct{})
	var samples []string

	var finiteCount int
	var numSum float64
	numMin, numMax := math.Inf(1), math.Inf(-1)
	allNumeric := true

	for _, row := range rows {
		val, exists := row[name]
		if !exists || val == nil {
			p.NullCount++
			continue
		}

		str := fmt.Sprintf("%v", val)
		uniqueSet[str] = struct{}{}

		if len(samples) < 3 {
			// Only add distinct sample values.
			isDup := slices.Contains(samples, str)
			if !isDup {
				samples = append(samples, str)
			}
		}

		f, err := toFloat64(val)
		switch {
		case err != nil:
			allNumeric = false
		case math.IsNaN(f) || math.IsInf(f, 0):
			// A number, and none that a mean or a smallest value can count.
		default:
			finiteCount++
			numSum += f
			numMin, numMax = min(numMin, f), max(numMax, f)
		}
	}

	nonNull := total - p.NullCount
	p.NullPct = roundPct(float64(p.NullCount) / float64(total) * 100)
	p.UniqueCount = len(uniqueSet)
	if nonNull > 0 {
		p.UniquePct = roundPct(float64(p.UniqueCount) / float64(nonNull) * 100)
	}
	p.SampleValues = samples

	// Determine type: numeric if all non-null values parse as numbers.
	if nonNull == 0 {
		p.Type = "null"
	} else if allNumeric {
		p.Type = "number"
		p.IsNumeric = true
		if finiteCount > 0 {
			p.MinVal = strconv.FormatFloat(numMin, 'f', -1, 64)
			p.MaxVal = strconv.FormatFloat(numMax, 'f', -1, 64)
			// Of numbers near the largest double, the sum can be past it.
			if mean := roundPct(numSum / float64(finiteCount)); !math.IsInf(mean, 0) {
				p.MeanVal = mean
			}
		}
	} else if isBooleanColumn(rows, name) {
		p.Type = "boolean"
	} else {
		p.Type = "string"
		// Still set min/max lexicographically for strings.
		if len(uniqueSet) > 0 {
			var minS, maxS string
			first := true
			for s := range uniqueSet {
				if first {
					minS = s
					maxS = s
					first = false
				} else {
					if s < minS {
						minS = s
					}
					if s > maxS {
						maxS = s
					}
				}
			}
			p.MinVal = minS
			p.MaxVal = maxS
		}
	}

	return p
}

func toFloat64(v any) (float64, error) {
	switch n := v.(type) {
	case string:
		return strconv.ParseFloat(n, 64)
	case common.Binary:
		return strconv.ParseFloat(string(n), 64)
	}
	f, ok := common.Float64(v)
	if !ok {
		return 0, fmt.Errorf("not numeric")
	}
	return f, nil
}

func isBooleanColumn(rows []common.DataRow, col string) bool {
	for _, row := range rows {
		val, ok := row[col]
		if !ok || val == nil {
			continue
		}
		switch v := val.(type) {
		case bool:
			continue
		case string:
			lower := v
			if lower == "true" || lower == "false" {
				continue
			}
			return false
		default:
			return false
		}
	}
	return true
}

func roundPct(v float64) float64 {
	return math.Round(v*100) / 100
}

// ExtractSchema extracts a SchemaSnapshot from a DataProfile.
func ExtractSchema(p *DataProfile) *SchemaSnapshot {
	if p == nil {
		return &SchemaSnapshot{Columns: []SchemaColumn{}}
	}
	cols := make([]SchemaColumn, len(p.Columns))
	for i, c := range p.Columns {
		cols[i] = SchemaColumn{
			Name:    c.Name,
			Type:    c.Type,
			NullPct: c.NullPct,
		}
	}
	return &SchemaSnapshot{Columns: cols}
}

// saveNodeProfile makes runtime schema and profile evidence available to
// lineage consumers. Profiling is intentionally bounded to a sample so a
// large successful node cannot turn observability into a second full scan,
// and runs off the node's own execution path — it is best-effort
// observability, not a correctness dependency of the run, and must not add
// profiling CPU or a synchronous DB write to every successful node's
// latency (and, since downstream nodes wait on this call's caller
// returning, to the pipeline's own wall-clock time).
func (r *Runner) saveNodeProfile(nodeID string, result nodeExecutionResult) {
	profiles, ok := r.store.(store.NodeProfileStore)
	if !ok || r.dryRun {
		return
	}
	if r.profileWG != nil {
		r.profileWG.Add(1)
	}
	go func() {
		if r.profileWG != nil {
			defer r.profileWG.Done()
		}
		defer func() {
			if rec := recover(); rec != nil {
				r.log(nodeID, models.LogLevelError, "PANIC while saving node profile for %s: %v", nodeID, rec)
			}
		}()

		profile := profileOf(result)
		if profile == nil {
			return
		}
		schema := ExtractSchema(profile)
		profileJSON, profileErr := json.Marshal(profile)
		schemaJSON, schemaErr := json.Marshal(schema)
		if profileErr != nil || schemaErr != nil {
			return
		}
		if err := profiles.SaveNodeProfile(r.run.ID, nodeID, string(profileJSON), string(schemaJSON), "[]"); err != nil {
			r.noteLineageGap(lineageProfile, nodeID, err)
		}
	}()
}

// profileOf is the profile of what a node returned, or nil when it returned no
// rows that this process has seen.
func profileOf(result nodeExecutionResult) *DataProfile {
	switch {
	case result.ports != nil:
		all := &DataProfile{}
		for _, port := range slices.Sorted(maps.Keys(result.ports)) {
			one := profileOf(result.ports[port])
			if one == nil {
				continue
			}
			for _, column := range one.Columns {
				column.Name, column.Output = port+"."+column.Name, port
				all.Columns = append(all.Columns, column)
			}
			all.RowCount += one.RowCount
			all.ColumnCount += one.ColumnCount
			all.ProfilingMs += one.ProfilingMs
		}
		return all
	case result.output != nil:
		sample := *result.output
		if len(sample.Rows) > 10000 {
			sample.Rows = sample.Rows[:10000]
		}
		profile := ProfileDataSet(&sample)
		profile.RowCount = len(result.output.Rows)
		return profile
	case result.outputRef != nil:
		profile := &DataProfile{RowCount: int(result.outputRef.RowCount), ColumnCount: len(result.outputRef.Columns)}
		for _, column := range result.outputRef.Columns {
			profile.Columns = append(profile.Columns, ColumnProfile{Name: column, Type: "unknown"})
		}
		return profile
	}
	return nil
}
