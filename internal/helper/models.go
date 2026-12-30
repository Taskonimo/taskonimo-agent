package helper

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// The lists of models are a help for the person who makes a role. The agent has the last word: a list may
// be old, and a model that is not in it may work.

const maxModels = 200

// claudeModels asks a session that ends before anybody says something, so no model is used. It is not a
// documented way: a version that does not know it answers with an error. The person's hooks and MCP servers
// have no part in it, and it leaves no conversation.
func claudeModels(ctx context.Context, ask asker) ([]proto.Model, error) {
	const id = "taskonimo-models"
	out, err := ask(ctx, question{input: `{"type":"control_request","request_id":"` + id + `","request":{"subtype":"list_models"}}` + "\n"},
		"--print", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json",
		"--strict-mcp-config", "--settings", `{"disableAllHooks":true}`, "--no-session-persistence")
	if err != nil {
		return nil, err
	}
	type row struct {
		Value    string   `json:"value"`
		Resolved string   `json:"resolvedModel"`
		Name     string   `json:"displayName"`
		Levels   []string `json:"supportedEffortLevels"`
		Disabled bool     `json:"disabled"`
	}
	var rows []row
	for line := range strings.Lines(out) { // other events may come before the answer
		var said struct {
			Type     string `json:"type"`
			Response struct {
				ID       string `json:"request_id"`
				Response struct {
					Models []row `json:"models"`
				} `json:"response"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(line), &said) == nil && said.Type == "control_response" && said.Response.ID == id {
			rows = said.Response.Response.Models
		}
	}
	var moving, now, others []proto.Model // in this order: the newest versions before the older ones
	for _, r := range rows {
		if r.Disabled || r.Value == "" {
			continue
		}
		m := proto.Model{ID: r.Value, Name: r.Name, Efforts: append([]string{}, r.Levels...)}
		is := m
		is.ID = r.Resolved
		switch {
		case r.Value == "default": // what a role without a model gets; its name is not one of a model
			is.Name = ""
		case r.Resolved == "" || strings.HasPrefix(r.Resolved, r.Value): // the same, perhaps with a date
			others = append(others, m)
			continue
		default: // "opus": today this one, some day another
			m.Newest = true
			moving = append(moving, m)
		}
		if is.ID != "" {
			now = append(now, is)
		}
	}
	for i, m := range now { // what the agent says about the version itself counts more
		if at := slices.IndexFunc(others, func(x proto.Model) bool { return x.ID == m.ID }); at >= 0 {
			now[i] = others[at]
		}
	}
	models := []proto.Model{}
	for _, m := range slices.Concat(moving, now, others) {
		if i := slices.IndexFunc(models, func(x proto.Model) bool { return x.ID == m.ID }); i < 0 {
			models = append(models, m)
		} else if models[i].Name == "" {
			models[i].Name = m.Name
		}
	}
	return models, nil
}

// museModels asks its server on stdio, which opens no conversation for this. It names levels too, but
// "muse acp" takes none. The server only knows the copy of the list Muse Code keeps, and there is none
// until its first conversation: then museOffers asks.
func museModels(ctx context.Context, ask asker) ([]proto.Model, error) {
	out, err := ask(ctx, question{input: `{"jsonrpc":"2.0","id":"1","method":"initialize","params":{"clientInfo":{"name":"taskonimo_agent","version":"1"},"capabilities":{}}}
{"jsonrpc":"2.0","method":"initialized","params":{}}
{"jsonrpc":"2.0","id":"2","method":"model/list","params":{}}
`}, "serve", "--no-session-log")
	if err != nil {
		return nil, err
	}
	var models []proto.Model
	for line := range strings.Lines(out) {
		var said struct {
			ID     any `json:"id"`
			Result struct {
				Models []struct {
					ID   string `json:"modelId"`
					Name string `json:"displayLabel"`
				} `json:"models"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(line), &said) != nil || said.ID != "2" {
			continue
		}
		for _, m := range said.Result.Models {
			models = append(models, proto.Model{ID: m.ID, Name: m.Name, Efforts: []string{}})
		}
	}
	if len(models) == 0 {
		return museOffers(ctx, ask)
	}
	return models, nil
}

// museOffers opens a conversation, in which nothing is said, and takes the models it offers. Its data is
// kept apart, so it is not among the conversations of the person. It is killed after its answer, because at
// an end of its own it would run the person's SessionEnd hooks; so that this does not cut off an update of
// Muse Code, none begins here. With --no-session-log it would offer its default model only.
func museOffers(ctx context.Context, ask asker) (models []proto.Model, err error) {
	const id = `"id":"taskonimo-open"`
	ctx, cancel := context.WithTimeout(ctx, checkTime/3) // the lists of the other agents wait for this one
	defer cancel()
	out, err := ask(ctx, question{until: id, data: "XDG_DATA_HOME", env: []string{"MUSE_NO_AUTO_UPDATE=1"}, input: `{"jsonrpc":"2.0","id":"1","method":"initialize","params":{"protocolVersion":1,"clientInfo":{"name":"taskonimo-agent","version":"1"},"clientCapabilities":{}}}
{"jsonrpc":"2.0",` + id + `,"method":"session/new","params":{"cwd":` + askedIn + `,"mcpServers":[]}}
`}, "acp")
	for line := range strings.Lines(out) {
		var said struct {
			ID     any        `json:"id"`
			Result acpSession `json:"result"`
		}
		if json.Unmarshal([]byte(line), &said) != nil || said.ID != "taskonimo-open" {
			continue
		}
		if option := said.Result.option("model"); option != nil {
			for _, model := range option.values() {
				models = append(models, proto.Model{ID: model, Efforts: []string{}})
			}
		}
	}
	return models, err
}

func codexModels(ctx context.Context, ask asker) ([]proto.Model, error) {
	out, err := ask(ctx, question{}, "debug", "models")
	if err != nil {
		return nil, err
	}
	var all struct {
		Models []struct {
			ID         string `json:"slug"`
			Name       string `json:"display_name"`
			Visibility string `json:"visibility"`
			Levels     []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &all); err != nil {
		return nil, err
	}
	var models []proto.Model
	for _, m := range all.Models {
		if m.Visibility == "hide" {
			continue
		}
		model := proto.Model{ID: m.ID, Name: m.Name, Efforts: []string{}}
		for _, l := range m.Levels {
			model.Efforts = append(model.Efforts, l.Effort)
		}
		models = append(models, model)
	}
	return models, nil
}

// kiroEfforts are those of "kiro-cli acp --help". It takes any other word too and says nothing.
var kiroEfforts = []string{"low", "medium", "high", "xhigh", "max"}

func kiroModels(ctx context.Context, ask asker) ([]proto.Model, error) {
	out, err := ask(ctx, question{}, "chat", "--list-models", "--format", "json")
	if err != nil {
		return nil, err
	}
	var all struct {
		Models []struct {
			ID string `json:"model_id"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &all); err != nil {
		return nil, err
	}
	var models []proto.Model
	for _, m := range all.Models {
		models = append(models, proto.Model{ID: m.ID, Efforts: kiroEfforts})
	}
	return models, nil
}

var antigravityModel = regexp.MustCompile(`(?m)^([a-z0-9][a-z0-9.-]*?)(?:-(low|medium|high|xhigh))?\t(.*)`)

// antigravityModels: the command names every model with every level (gemini-x-high), a session takes the
// two apart.
func antigravityModels(ctx context.Context, ask asker) (models []proto.Model, err error) {
	out, err := ask(ctx, question{}, "models")
	for _, m := range antigravityModel.FindAllStringSubmatch(out, -1) {
		i := slices.IndexFunc(models, func(x proto.Model) bool { return x.ID == m[1] })
		if i < 0 {
			name := m[3]
			if at := strings.LastIndex(name, " ("); m[2] != "" && at > 0 { // "Gemini X (High)"
				name = name[:at]
			}
			models, i = append(models, proto.Model{ID: m[1], Name: strings.TrimSpace(name), Efforts: []string{}}), len(models)
		}
		if m[2] != "" {
			models[i].Efforts = append(models[i].Efforts, m[2])
		}
	}
	return models, err
}

var grokModel = regexp.MustCompile(`(?m)^\s+(?:[*-]\s+)?(grok[\w.:-]*)(?:\s|$)`)

func grokModels(ctx context.Context, ask asker) (models []proto.Model, err error) {
	out, err := ask(ctx, question{}, "models")
	_, list, _ := strings.Cut(out, "Available models:")
	for _, m := range grokModel.FindAllStringSubmatch(list, -1) {
		models = append(models, proto.Model{ID: m[1], Efforts: []string{}})
	}
	return models, err
}

var openCodeModel = regexp.MustCompile(`(?m)^[\w.-]+/[\w./:@-]+$`)

// openCodeModels asks a private server of OpenCode: the command alone would leave a service running.
func openCodeModels(ctx context.Context, ask asker) (models []proto.Model, err error) {
	out, err := ask(ctx, question{}, "models", "--standalone")
	for _, id := range openCodeModel.FindAllString(out, -1) {
		models = append(models, proto.Model{ID: id, Efforts: []string{}})
	}
	return models, err
}

// offer is what an agent said about its models.
type offer struct {
	program string
	version time.Time // when the program's file changed
	asked   time.Time
	models  []proto.Model
	told    bool // the server knows
}

// stale: another version of the program, or a day later. Without an answer it is asked again in an hour.
func (o offer) stale(program string, version time.Time) bool {
	wait := 24 * time.Hour
	if o.models == nil {
		wait = time.Hour
	}
	return o.program != program || !o.version.Equal(version) || time.Since(o.asked) > wait
}

// askAll asks the agents whose lists are not known, or with again all of them, at once, and answers what
// they said. nil: there is nothing to ask.
func askAll(ctx context.Context, path string, agents []Found, known map[string]offer, again bool) func() map[string]offer {
	due := map[string]offer{}
	var who []Found
	for _, f := range agents {
		if !f.Ready() || f.models == nil {
			continue
		}
		info, err := os.Stat(f.Program)
		if err != nil || (!again && !known[f.Code].stale(f.Program, info.ModTime())) {
			continue
		}
		due[f.Code] = offer{program: f.Program, version: info.ModTime(), asked: time.Now()}
		who = append(who, f)
	}
	if len(who) == 0 {
		return nil
	}
	return func() map[string]offer {
		ctx, cancel := context.WithTimeout(ctx, checkTime)
		defer cancel()
		said := make([][]proto.Model, len(who))
		var wg sync.WaitGroup
		for i, f := range who {
			wg.Go(func() {
				if models, err := f.models(ctx, askerOf(f.Program, path)); err == nil {
					said[i] = models[:min(len(models), maxModels)]
				}
			})
		}
		wg.Wait()
		for i, f := range who {
			o := due[f.Code]
			o.models = said[i]
			due[f.Code] = o
		}
		return due
	}
}

// heard takes what the agents said and tells whether the server has to know. An agent that says nothing
// today keeps the list it gave before.
func heard(known, said map[string]offer) (news bool) {
	for code, o := range said {
		before := known[code]
		if len(o.models) == 0 {
			o.models = before.models
		}
		o.told = before.told && reflect.DeepEqual(before.models, o.models)
		known[code] = o
		news = news || (!o.told && len(o.models) > 0)
	}
	return news
}

// untold are the lists the server does not know yet.
func untold(known map[string]offer) map[string][]proto.Model {
	lists := map[string][]proto.Model{}
	for code, o := range known {
		if !o.told && len(o.models) > 0 {
			lists[code] = o.models
		}
	}
	return lists
}
