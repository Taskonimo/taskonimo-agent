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
	Agents        []string `json:"agents"`   // codes of the agents that can work here; never null: that means Claude Code
	Parallel      bool     `json:"parallel"` // this helper works on several runs and passes on model and effort
	Chains        bool     `json:"chains"`   // this helper keeps one copy for a chain and knows Later and Back
	// Carries are the links whose folder has a remote, so the code of a chain can go to another computer.
	Carries []string `json:"carries,omitempty"`
	// LinkAgents are the agents allowed for a project, by link, where they are not all of Agents. Absent:
	// nothing changed; empty: there is no such project.
	LinkAgents map[string][]string `json:"linkAgents,omitzero"`
	// Models is what an agent offers, by its code, when it changed.
	Models map[string][]Model `json:"models,omitempty"`
	// AsksModels: this helper asks the agents again when the server says AskModels. ModelsAsked: it did, for
	// this wish.
	AsksModels  bool   `json:"asksModels,omitempty"`
	ModelsAsked string `json:"modelsAsked,omitempty"`
}

type Model struct {
	ID string `json:"id"`
	// Name is what a person knows it by, where the agent has another name for it.
	Name string `json:"name,omitempty"`
	// Newest: the agent keeps ID for its newest model of a kind, and Name is what that is now.
	Newest  bool     `json:"newest,omitempty"`
	Efforts []string `json:"efforts"` // its reasoning levels, where the agent tells them
}

type SyncAnswer struct {
	Computer struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"computer"`
	Links     []Link   `json:"links"`
	Working   *string  `json:"working"`
	Runs      []string `json:"runs"` // all runs at work here; null from a server that knows only one
	Ended     []string `json:"ended"`
	Claimable bool     `json:"claimable"`
	LookIn    int      `json:"lookIn,omitempty"`    // seconds until a run that waits for its time can be taken
	AskModels string   `json:"askModels,omitempty"` // the wish of the person to have the lists of models read again
}

// AtWork are the runs this computer should be working on.
func (s SyncAnswer) AtWork() []string {
	if s.Runs == nil && s.Working != nil {
		return []string{*s.Working}
	}
	return s.Runs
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

type ClaimRequest struct {
	Have []string `json:"have"` // the runs the helper works on now
}

type ClaimAnswer struct {
	Run   string `json:"run"`
	Turn  int    `json:"turn"`
	First bool   `json:"first"`
	Agent string `json:"agent"` // absent from an older server: Claude Code
	Place int    `json:"place"` // its number among the runs at work here, from 1; 0 from an older server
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
	Model        string   `json:"model,omitempty"` // what the role of the run names
	Effort       string   `json:"effort,omitempty"`
	Chain        *Chain   `json:"chain,omitempty"`    // the run is a stage of one
	Handover     string   `json:"handover,omitempty"` // what other stages of the chain say; not words of the person
	Answers      []string `json:"answers,omitempty"`  // the ends this turn may have besides Waiting, Ready and Failed
	MCP          struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	} `json:"mcp"`
}

// Chain is a list of stages a task goes through. All its runs on a computer work in one copy of the project.
type Chain struct {
	ID    string `json:"id"`
	First bool   `json:"first"`           // there is no copy yet
	Carry bool   `json:"carry,omitempty"` // hand the code over when the turn ends
	From  *From  `json:"from,omitempty"`  // the newest code is on another computer
}

// From is the commit that holds the newest code of a chain, and the branch it belongs to.
type From struct {
	Commit string `json:"commit"`
	Branch string `json:"branch"`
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
	Later   = "later" // go on after WakeIn minutes
	Back    = "back"  // an earlier stage of the chain has to change its work first
)

type FinishRequest struct {
	Turn           int      `json:"turn"`
	ClientID       string   `json:"clientId"`
	Status         string   `json:"status"`
	WakeIn         int      `json:"wakeIn,omitempty"`
	Message        string   `json:"message"`
	Options        []string `json:"options"`
	PullRequestURL string   `json:"pullRequestUrl"`
	Branch         string   `json:"branch"`
	Failure        string   `json:"failure"`
	FailureDetail  string   `json:"failureDetail"`
	Code           string   `json:"code,omitempty"`        // the commit that hands over the code of a chain
	CodeFailure    string   `json:"codeFailure,omitempty"` // why there is none
}

type FinishAnswer struct {
	State string `json:"state"`
}

type ErrorAnswer struct {
	Error   string `json:"error"`
	Command string `json:"command,omitempty"`
}
