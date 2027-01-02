package plugin

// Marked is a text with marked parts, as a column of a Row or of a list's answer: a served
// page shows them bold. For the words that a search looked for, for instance.
type Marked struct {
	Text string `json:"text"`
	// Marks are from and to, in bytes of Text, in order.
	Marks [][2]int `json:"marks,omitempty"`
}
