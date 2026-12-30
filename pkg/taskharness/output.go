package taskharness

// OutputPort is an output of a task that names its outputs. The task then
// returns one value for each, under the names, and the adapter writes each as
// its declared kind into a folder of its own below the staging folder.
type OutputPort struct {
	Port string `json:"port"`
	// Kind is dataset, artifact or collection. Another one, or none, is a value
	// in the result itself.
	Kind      string `json:"kind,omitempty"`
	MediaType string `json:"media_type,omitempty"` // of an artifact
	// Optional says that the task may leave this output out.
	Optional bool `json:"optional,omitempty"`
}
