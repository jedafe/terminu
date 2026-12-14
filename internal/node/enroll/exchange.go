// Enrollment HTTP exchange shapes — POST /api/nodes/enroll request and
// response. No bearer token exists anywhere in the runtime protocol.
package enroll

// ExchangeCap bounds request/response bodies before decode.
const ExchangeCap = 64 * 1024

// Request is the node's machine enrollment request.
type Request struct {
	V               int    `json:"v"`
	EnrollmentID    string `json:"enrollment_id"`
	NodeID          string `json:"node_id"`
	Secret          string `json:"secret"`
	PublicKey       string `json:"public_key"` // base64url raw 32-byte key
	KeyVersion      int    `json:"key_version"`
	KeySignature    string `json:"key_signature"` // base64url transcript signature
	ControlProtocol struct {
		Min int `json:"min"`
		Max int `json:"max"`
	} `json:"control_protocol"`
	HostProtocol struct {
		Min int `json:"min"`
		Max int `json:"max"`
	} `json:"host_protocol"`
	Build struct {
		Version string `json:"version"`
		GOOS    string `json:"goos"`
		GOARCH  string `json:"goarch"`
	} `json:"build"`
	Host struct {
		Hostname string `json:"hostname"`
		OSUser   string `json:"os_user"`
		BootID   string `json:"boot_id"`
	} `json:"host"`
}

// Response is a successful enrollment answer — node identity, negotiated
// protocol, central build, registration time, fixed control path.
type Response struct {
	V                int    `json:"v"`
	NodeID           string `json:"node_id"`
	SelectedProtocol int    `json:"selected_protocol"`
	CentralVersion   string `json:"central_version"`
	RegisteredAt     string `json:"registered_at"` // RFC3339
	ControlPath      string `json:"control_path"`
}

// ControlWSPath is the fixed machine channel path enrolled nodes dial.
const ControlWSPath = "/ws/node-control"

// EnrollPath is the fixed machine enrollment endpoint.
const EnrollPath = "/api/nodes/enroll"
