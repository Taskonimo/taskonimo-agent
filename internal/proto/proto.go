// Package proto holds the messages between the helper and the Taskonimo server. testdata is a copy of
// api/agent/examples of the Taskonimo repository; both repositories test their shapes against it.
package proto

// Version is the protocol of this helper, sent as Header with every request. A server that needs a
// newer one answers 426.
const (
	Version = "1"
	Header  = "Taskonimo-Agent-Protocol"
)

// Limits of the server.
const (
	MaxSteps   = 100
	MaxDetail  = 200
	MaxMessage = 20000
	MaxFailure = 2000
)

type ConnectRequest struct {
	Name          string `json:"name"`
	Platform      string `json:"platform"`
	HelperVersion string `json:"helperVersion"`
	Folder        string `json:"folder"`
}

type ConnectAnswer struct {
	DeviceCode string `json:"deviceCode"`
	UserCode   string `json:"userCode"`
	URL        string `json:"url"`
	ExpiresIn  int    `json:"expiresIn"`
	Interval   int    `json:"interval"`
}

type PollRequest struct {
	DeviceCode string `json:"deviceCode"`
}

type PollAnswer struct {
	Status string `json:"status"`
	Token  string `json:"token,omitempty"`
}

type SyncRequest struct {
	HelperVersion string   `json:"helperVersion"`
	Known         []string `json:"known"`
	Agents        []string `json:"agents"` // codes of the agents that can work here; never null: that means Claude Code
}

type SyncAnswer struct {
	Computer struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"computer"`
	Links     []Link   `json:"links"`
	Working   *string  `json:"working"`
	Ended     []string `json:"ended"`
	Claimable bool     `json:"claimable"`
}

type Link struct {
	ID      string `json:"id"`
	Folder  string `json:"folder"`
	Project struct {
		ID   string `json:"id"`
		Key  string `json:"key"`
		Name string `json:"name"`
	} `json:"project"`
}

type ClaimAnswer struct {
	Run   string `json:"run"`
	Turn  int    `json:"turn"`
	First bool   `json:"first"`
	Agent string `json:"agent"` // absent from an older server: Claude Code
	Task  struct {
		Key   string `json:"key"`
		Title string `json:"title"`
	} `json:"task"`
	Link struct {
		ID     string `json:"id"`
		Folder string `json:"folder"`
	} `json:"link"`
	Messages     []string `json:"messages"`
	Brief        string   `json:"brief"`
	Instructions string   `json:"instructions"`
	MCP          struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	} `json:"mcp"`
}

type Step struct {
	ClientID string `json:"clientId"`
	Step     string `json:"step"`
	Detail   string `json:"detail"`
}

type ProgressRequest struct {
	Turn         int    `json:"turn"`
	Workdir      string `json:"workdir,omitempty"`
	Branch       string `json:"branch,omitempty"`
	Conversation string `json:"conversation,omitempty"` // the agent's own id, where it is not the run's
	Steps        []Step `json:"steps"`
}

type ProgressAnswer struct {
	Current bool `json:"current"`
}

// The ways a turn ends.
const (
	Waiting = "waiting"
	Ready   = "ready"
	Failed  = "failed"
)

type FinishRequest struct {
	Turn           int      `json:"turn"`
	ClientID       string   `json:"clientId"`
	Status         string   `json:"status"`
	Message        string   `json:"message"`
	Options        []string `json:"options"`
	PullRequestURL string   `json:"pullRequestUrl"`
	Branch         string   `json:"branch"`
	Failure        string   `json:"failure"`
	FailureDetail  string   `json:"failureDetail"`
}

type FinishAnswer struct {
	State string `json:"state"`
}

type ErrorAnswer struct {
	Error   string `json:"error"`
	Command string `json:"command,omitempty"`
}
