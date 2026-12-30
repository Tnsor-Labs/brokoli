package taskharness

// InputFile is a file with the rows that a task gets on one input port. The
// worker writes it into the attempt's folder and lists it in the adapter's
// invocation, and the adapter passes the rows under the port's name.
type InputFile struct {
	Port string `json:"port"`
	Path string `json:"path"`
	// Codec is ndjson/v1, or arrow-ipc/v1 for one or more Arrow streams after
	// each other, which only the Python adapter reads.
	Codec string `json:"codec"`
	// As is what the task gets: "rows", or "table" for a pyarrow.Table, from
	// either codec.
	As string `json:"as"`
}
