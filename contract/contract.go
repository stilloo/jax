// Package contract defines the versioned JSON protocol for runtime backends.
package contract

const Version = 1

const (
	StateWorking     = "working"
	StateIdle        = "idle"
	StateBlocked     = "blocked"
	StateExited      = "exited"
	StateUnknown     = "unknown"
	StateUnsupported = "unsupported"
)

type CapabilitiesResp struct {
	Contract int      `json:"contract"`
	Ops      []string `json:"ops"`
	Hosts    bool     `json:"hosts"`
}

type SpawnReq struct {
	Name       string            `json:"name"`
	Cwd        string            `json:"cwd"`
	Argv       []string          `json:"argv"`
	Env        map[string]string `json:"env"`
	Headless   bool              `json:"headless"`
	TrustPaths []string          `json:"trust_paths"`
}

type SpawnResp struct {
	Handle string `json:"handle"`
}

type DoorbellReq struct {
	Handle string `json:"handle"`
	Text   string `json:"text"`
}

type CaptureReq struct {
	Handle string `json:"handle"`
	Lines  int    `json:"lines"`
}

type CaptureResp struct {
	Text string `json:"text"`
}

type StopReq struct {
	Handle string `json:"handle"`
}

type WaitReq struct {
	Handle   string `json:"handle"`
	TimeoutS int    `json:"timeout_s"`
}

type WaitResp struct {
	Exited bool `json:"exited"`
	Code   int  `json:"code"`
}

type StatusReq struct {
	Handle string `json:"handle"`
}

type StatusResp struct {
	State string `json:"state"`
	Since string `json:"since"`
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ErrorResp struct {
	Error Error `json:"error"`
}
