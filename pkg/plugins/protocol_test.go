package plugins

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The lines are written out as a plugin prints them, since plugins in any
// language depend on these names.
func TestProgressOfAPlugin(t *testing.T) {
	int64p := func(n int64) *int64 { return &n }
	for line, want := range map[string]Progress{
		`{"type":"progress","progress":{"current":21,"total":100,"unit":"pages","rows_in":5,"rows_out":6300,"bytes_in":50200000,"bytes_out":31800000,"rate":1.7,"message":"Fetched offset 6000","timestamp":"2026-01-02T03:04:05Z"}}`: {
			Current: int64p(21), Total: int64p(100), Unit: "pages", RowsIn: 5, RowsOut: 6300, BytesIn: 50200000,
			BytesOut: 31800000, Rate: 1.7, Message: "Fetched offset 6000", Timestamp: "2026-01-02T03:04:05Z",
		},
		// A total that is not known is not a total of zero.
		`{"type":"progress","progress":{"current":7,"unit":"pages"}}`:           {Current: int64p(7), Unit: "pages"},
		`{"type":"progress","progress":{"current":7,"total":0,"unit":"pages"}}`: {Current: int64p(7), Total: int64p(0), Unit: "pages"},
	} {
		if got := decodeOne(t, line); got.Type != MsgProgress || !reflect.DeepEqual(got.Progress, &want) {
			t.Errorf("%s\nis read as %s %+v", line, got.Type, got.Progress)
		}
	}
}

// The params of a unit of `plan` go back to the plugin as they came.
func TestWorkUnitOfAPlugin(t *testing.T) {
	got := decodeOne(t, `{"type":"work_unit","work_unit":{"unit_id":"page-6","label":"page 6 of ~unknown","params":{"offset":3000,"limit":500}}}`)
	want := &WorkUnit{UnitID: "page-6", Label: "page 6 of ~unknown", Params: map[string]any{"offset": json.Number("3000"), "limit": json.Number("500")}}
	if got.Type != MsgWorkUnit || !reflect.DeepEqual(got.WorkUnit, want) {
		t.Errorf("read as %s %+v", got.Type, got.WorkUnit)
	}
}

func decodeOne(t *testing.T, line string) Message {
	t.Helper()
	var got []Message
	if err := DecodeStream(strings.NewReader(line+"\n"), func(m Message) error { got = append(got, m); return nil }); err != nil || len(got) != 1 {
		t.Fatalf("%s: %d messages, %v", line, len(got), err)
	}
	return got[0]
}

// TestDecodeStream_UnknownTypeIgnored guards the compatibility rule
// MsgProgress relies on: a host must ignore message types it does not
// know rather than failing the stream. Without this, adding any future
// message type would break every older host.
func TestDecodeStream_UnknownTypeIgnored(t *testing.T) {
	in := `{"type":"future_thing","whatever":1}
{"type":"record","data":{"id":1}}
{"type":"progress","progress":{"current":1}}
`
	var records int
	if err := DecodeStream(strings.NewReader(in), func(m Message) error {
		if m.Type == MsgRecord {
			records++
		}
		return nil
	}); err != nil {
		t.Fatalf("DecodeStream: %v", err)
	}
	if records != 1 {
		t.Errorf("unknown message type disrupted the stream: got %d records, want 1", records)
	}
}
