package contract

type ForgeLandedReq struct {
	Repo string `json:"repo"`
	Ref  string `json:"ref"`
	Head string `json:"head"`
	Base string `json:"base"`
}
type ForgeLandedResp struct {
	State  string `json:"state"`
	Head   string `json:"head"`
	Detail string `json:"detail,omitempty"`
}
type ForgeChecksReq struct {
	Repo string `json:"repo"`
	Ref  string `json:"ref"`
	Head string `json:"head"`
}
type ForgeChecksResp struct {
	State  string `json:"state"`
	Detail string `json:"detail"`
}
type ForgeVerdictReq struct {
	Repo        string `json:"repo"`
	Ref         string `json:"ref"`
	Head        string `json:"head"`
	Ticket      string `json:"ticket"`
	SpecVersion int    `json:"spec_version"`
	Result      string `json:"result"`
	Text        string `json:"text"`
}
