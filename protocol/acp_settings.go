package protocol

// ACPSetting is a non-model choice advertised by a running agent. Kind is
// mode (legacy), select or boolean. Boolean values use "true" and "false".
type ACPSetting struct {
	Kind        string             `json:"kind"`
	ID          string             `json:"id"`
	Name        string             `json:"name,omitempty"`
	Description string             `json:"description,omitempty"`
	Category    string             `json:"category,omitempty"`
	Current     string             `json:"current"`
	Options     []RuntimeModelInfo `json:"options"`
}
