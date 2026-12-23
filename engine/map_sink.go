package engine

// Mapping a sink over partitions of its input (ADR-050 phase 1, #967).
//
// A sink's `map` block names, in group_by, the columns that split its input:
// each distinct value of them is one item, and the item writes all of its
// rows. Without group_by every row is an item of its own. The item's values
// are the group_by columns', or the row's.
//
// Each kind of sink has a rule that keeps two items out of each other's way:
//
//   - sink_file: the path has to use an item value, two items may not come
//     out at the same path, and a value stays inside its part of the path;
//   - sink_db: upsert only. The items commit one by one, so a run that fails
//     half way and is resumed writes the first half again, which an append
//     would double and an overwrite would wipe;
//   - sink_api: item values go where source_api's do (map_api.go).

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// mappableSinks are the mappable node types that map over partitions.
var mappableSinks = map[models.NodeType]bool{
	models.NodeTypeSinkFile: true,
	models.NodeTypeSinkDB:   true,
	models.NodeTypeSinkAPI:  true,
}

// mappedSinkErrors checks a sink's `map` block and its ${item...} references,
// when the pipeline is saved and when the node runs.
func mappedSinkErrors(n models.Node) []string {
	where := fmt.Sprintf("Node %q", n.Name)
	if !nodeIsMapped(n) {
		if path := firstItemReferencePath(n.Config, ""); path != "" {
			return []string{fmt.Sprintf("%s: ${item...} in '%s': item references are only available in a node with a 'map' block", where, path)}
		}
		return nil
	}
	cfg, err := parseMapConfig(n)
	if err != nil {
		return []string{err.Error()}
	}
	var errs []string
	add := func(format string, args ...interface{}) {
		errs = append(errs, where+": "+fmt.Sprintf(format, args...))
	}
	if len(cfg.Over) != 1 {
		add("a sink maps over one upstream node, and 'map.over' names %d", len(cfg.Over))
	}
	switch n.Type {
	case models.NodeTypeSinkFile:
		if path := getStr(n.Config, "path"); path != "" && !containsItemReference(path) {
			add("'path' is the same for every item, so each would write over the last; put an item value in it, such as orders_${item.region}.csv")
		}
		if path := itemReferenceOutside(n.Config, "path"); path != "" {
			add("${item...} in '%s': on a sink_file, item values can only appear in 'path'", path)
		}
	case models.NodeTypeSinkDB:
		if !strings.EqualFold(strings.TrimSpace(sinkMode(n)), ModeUpsert) {
			add("a mapped sink_db needs \"mode\": \"upsert\": its items commit one by one, so a resumed run writes some of them again")
		}
		for _, setting := range []string{"create_table", "truncate"} {
			if configBool(n.Config[setting]) {
				add("'%s' cannot be used with 'map': every item would do it to the same table", setting)
			}
		}
		if path := itemReferenceOutside(n.Config); path != "" {
			add("${item...} in '%s': a sink_db takes no item values, because a table name cannot come from data", path)
		}
	case models.NodeTypeSinkAPI:
		for _, msg := range apiItemPositionErrors(n.Config) {
			add("%s", msg)
		}
	}
	return errs
}

// itemReferenceOutside is the config path of the first ${item...} reference
// in a setting other than allowed, or "".
func itemReferenceOutside(config map[string]interface{}, allowed ...string) string {
	rest := make(map[string]interface{}, len(config))
	for k, v := range config {
		if k != "map" && !slices.Contains(allowed, k) {
			rest[k] = v
		}
	}
	return firstItemReferencePath(rest, "")
}

// partitionRows splits a sink's input into the items it maps over: the
// values that name each, and the rows it writes. Partitions are in the order
// their first rows are, and rows keep theirs.
func partitionRows(cfg *expansionConfig, input *common.DataSet) ([]common.DataRow, []*common.DataSet, error) {
	if len(cfg.GroupBy) == 0 {
		parts := make([]*common.DataSet, len(input.Rows))
		for i := range input.Rows {
			parts[i] = &common.DataSet{Columns: input.Columns, Rows: input.Rows[i : i+1]}
		}
		return input.Rows, parts, nil
	}
	var items []common.DataRow
	var parts []*common.DataSet
	index := make(map[string]int)
	for i, row := range input.Rows {
		key, err := partitionKey(cfg.GroupBy, row)
		if err != nil {
			return nil, nil, fmt.Errorf("row %d %w", i+1, err)
		}
		at, ok := index[key]
		if !ok {
			at = len(parts)
			index[key] = at
			item := make(common.DataRow, len(cfg.GroupBy))
			for _, column := range cfg.GroupBy {
				item[column] = row[column]
			}
			items = append(items, item)
			parts = append(parts, &common.DataSet{Columns: input.Columns})
		}
		parts[at].Rows = append(parts[at].Rows, row)
	}
	return items, parts, nil
}

// partitionKey is what identifies the partition a row is in: the text of
// its group_by values, escaped when there are several so that no two
// combinations read the same.
func partitionKey(groupBy []string, row common.DataRow) (string, error) {
	values := make([]string, len(groupBy))
	for i, column := range groupBy {
		value, ok := row[column]
		if !ok || value == nil {
			return "", fmt.Errorf("has no value in column %q (map.group_by)", column)
		}
		values[i] = itemValueText(value)
		if len(groupBy) > 1 {
			values[i] = url.PathEscape(values[i])
		}
	}
	return strings.Join(values, "/"), nil
}

// runMappedSink writes each partition of a sink's input as an item of its
// own, through fanOut. Items run on this runner.
func (r *Runner) runMappedSink(ctx context.Context, node models.Node, inputSchema columnSchema, edgeInputsByFrom map[string]*common.DataSet, nodeAttempt int) error {
	if errs := mappedSinkErrors(node); len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	cfg, err := parseMapConfig(node)
	if err != nil {
		return err
	}
	var input *common.DataSet
	for _, from := range cfg.Over {
		if input = edgeInputsByFrom[from]; input == nil {
			return fmt.Errorf("node %s (%s): map.over names %q, which has no output here (a missing edge, or a node that wrote none)", node.Name, node.ID, from)
		}
	}
	if slices.Contains(input.Columns, "sql_output") {
		return fmt.Errorf("node %s (%s): the input is SQL text from a sql_generate node, which is one script and has no partitions to map over", node.Name, node.ID)
	}
	items, parts, err := partitionRows(cfg, input)
	if err != nil {
		return fmt.Errorf("node %s (%s): %w", node.Name, node.ID, err)
	}

	// What two items would do to each other is known before either writes.
	switch node.Type {
	case models.NodeTypeSinkFile:
		err = distinctItemPaths(getStr(node.Config, "path"), items)
	case models.NodeTypeSinkDB:
		err = distinctItemKeys(cfg.GroupBy, configStringSlice(node.Config["key_columns"]), parts)
	}
	if err != nil {
		return fmt.Errorf("node %s (%s): %w", node.Name, node.ID, err)
	}

	write := func(ctx context.Context, i int) error {
		switch node.Type {
		case models.NodeTypeSinkFile:
			path, err := bindItemPath(getStr(node.Config, "path"), items[i])
			if err != nil {
				return err
			}
			bound := node
			bound.Config = withConfig(node.Config, "path", path)
			_, err = r.runSinkFile(ctx, bound, parts[i])
			return err
		case models.NodeTypeSinkAPI:
			config, err := bindAPIItem(node.Config, items[i])
			if err != nil {
				return err
			}
			bound := node
			bound.Config = config
			_, err = r.runSinkAPI(ctx, bound, parts[i])
			return err
		default:
			_, err := r.runSinkDB(ctx, node, parts[i], inputSchema, nodeAttempt)
			return err
		}
	}

	timeoutSec := int(defaultNodeTimeout.Seconds())
	if t, ok := node.Config["timeout"].(float64); ok && t > 0 {
		timeoutSec = int(t)
	}
	_, err = r.fanOut(ctx, node, cfg, items, nodeAttempt, false, func(ctx context.Context, i int, key string) (*common.DataSet, error) {
		return r.executeMappedInstance(ctx, node, nodeAttempt, i, key, len(items), timeoutSec, false, func(ctx context.Context, _ int64, _ bool) (*common.DataSet, string, error) {
			if err := write(ctx, i); err != nil {
				return nil, "", err
			}
			// Empty, and not nil: fanOut keeps a result, and a retry must
			// not write this item again.
			return &common.DataSet{Columns: []string{}, Rows: []common.DataRow{}}, "", nil
		})
	})
	return err
}

// bindItemPath puts an item's values into a sink_file's path. A value stays
// inside its part of the path: it cannot add a directory or leave one.
func bindItemPath(pattern string, item common.DataRow) (string, error) {
	var bad string
	path, err := substituteItemText(pattern, item, func(value string) string {
		if value == "" || strings.ContainsAny(value, `/\`) || strings.ContainsFunc(value, unicode.IsControl) {
			bad = fmt.Sprintf("%q", value)
		}
		return value
	})
	if err != nil {
		return "", fmt.Errorf("'path': %w", err)
	}
	if bad != "" {
		return "", fmt.Errorf("'path': the item value %s cannot be part of a file name: it is empty, or has a slash or a control character", bad)
	}
	for _, part := range strings.Split(path, "/") {
		if part == "." || part == ".." {
			return "", fmt.Errorf("'path': an item value made the part %q, which names another directory", part)
		}
	}
	return path, nil
}

// distinctItemPaths refuses two items that would write the same file. An
// item whose path cannot be made fails on its own when it runs.
func distinctItemPaths(pattern string, items []common.DataRow) error {
	first := make(map[string]int, len(items))
	for i, item := range items {
		path, err := bindItemPath(pattern, item)
		if err != nil {
			continue
		}
		if other, ok := first[path]; ok {
			return fmt.Errorf("items %d and %d would both write %s; group by the columns the path uses (map.group_by), or use more of them in the path", other+1, i+1, path)
		}
		first[path] = i
	}
	return nil
}

// distinctItemKeys refuses a table row that two items would upsert: they
// write at the same time, so which one stays would be chance.
func distinctItemKeys(groupBy, keyColumns []string, parts []*common.DataSet) error {
	if len(keyColumns) == 0 {
		return nil // runSinkDB says what is missing
	}
	if len(groupBy) > 0 && !slices.ContainsFunc(groupBy, func(c string) bool { return !slices.Contains(keyColumns, c) }) {
		return nil // rows of two partitions differ in the key
	}
	owner := make(map[string]int)
	for i, part := range parts {
		for _, row := range part.Rows {
			values := make([]string, len(keyColumns))
			for c, column := range keyColumns {
				values[c] = url.PathEscape(itemValueText(row[column]))
			}
			key := strings.Join(values, "/")
			if other, ok := owner[key]; ok && other != i {
				return fmt.Errorf("items %d and %d both write the row with %s = %s, and which would stay is chance; include %s in map.group_by, or remove the duplicate first",
					other+1, i+1, strings.Join(keyColumns, ", "), strings.Join(values, ", "), strings.Join(keyColumns, ", "))
			}
			owner[key] = i
		}
	}
	return nil
}
