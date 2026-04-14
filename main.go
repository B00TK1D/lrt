package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/expr-lang/expr"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Token     string            `yaml:"token"`
	Interval  int               `yaml:"interval"`
	Endpoints map[string]string `yaml:"endpoints"`
}

type AlertRule struct {
	Trigger  string `yaml:"trigger"`
	Template string `yaml:"template"`
	Targets  string `yaml:"targets"`
}

type Alerts map[string]AlertRule

var (
	config Config
	alerts Alerts

	prevSnapshot = make(map[string]interface{})
	currSnapshot = make(map[string]interface{})
	cacheMutex   sync.Mutex

	session *discordgo.Session

	sentMessages      = make(map[string]string)
	sentMessagesMutex sync.Mutex
	alertStates       = make(map[string]bool)
	alertStatesMutex  sync.Mutex
)

// ================= MAIN =================

func main() {
	loadConfig()
	loadAlerts()

	var err error
	session, err = discordgo.New("Bot " + config.Token)
	if err != nil {
		panic(err)
	}

	session.AddHandler(interactionHandler)
	session.AddHandler(messageCreateHandler)

	err = session.Open()
	if err != nil {
		panic(err)
	}

	registerCommands()

	fmt.Println("Bot running...")

	go startScheduler()

	select {}
}

// ================= CONFIG =================

func loadConfig() {
	data, err := os.ReadFile("config.yaml")
	if err != nil {
		panic(err)
	}
	yaml.Unmarshal(data, &config)
}

func saveConfig() {
	data, _ := yaml.Marshal(config)
	os.WriteFile("config.yaml", data, 0644)
}

func loadAlerts() {
	data, err := os.ReadFile("alerts.yaml")
	if err != nil {
		alerts = make(Alerts)
		return
	}
	if err := yaml.Unmarshal(data, &alerts); err != nil || alerts == nil {
		alerts = make(Alerts)
	}
}

func saveAlerts() {
	data, _ := yaml.Marshal(alerts)
	os.WriteFile("alerts.yaml", data, 0644)
}

// ================= SCHEDULER =================

func startScheduler() {
	ticker := time.NewTicker(time.Duration(config.Interval) * time.Second)

	for {
		runCycle()
		<-ticker.C
	}
}

func runCycle() {
	results := fetchAllEndpoints()

	cacheMutex.Lock()

	old := currSnapshot
	newSnap := results

	prevSnapshot = old
	currSnapshot = newSnap

	cacheMutex.Unlock()

	if old == nil || len(old) == 0 {
		return
	}

	evaluateAlerts(old, newSnap, false)
}

// ================= FETCH =================

func fetchAllEndpoints() map[string]interface{} {
	var wg sync.WaitGroup
	results := make(map[string]interface{})
	mu := sync.Mutex{}

	for name, ep := range config.Endpoints {
		wg.Add(1)

		go func(name, url string) {
			defer wg.Done()

			resp, err := http.Get(string(url))
			if err != nil {
				fmt.Println("HTTP error:", err)
				return
			}
			defer resp.Body.Close()

			body, _ := io.ReadAll(resp.Body)

			var data interface{}
			if err := json.Unmarshal(body, &data); err != nil {
				fmt.Println("JSON error:", err)
				return
			}

			mu.Lock()
			results[name] = data
			mu.Unlock()

		}(name, ep)
	}

	wg.Wait()
	return results
}

// ================= ALERT ENGINE =================

func evaluateAlert(name string, rule AlertRule, oldData, newData map[string]interface{}, dryrun bool) error {
	env := map[string]interface{}{
		"old": oldData,
		"new": newData,
	}

	program, err := expr.Compile(rule.Trigger, expr.Env(env))
	if err != nil {
		return fmt.Errorf("Trigger compile error: %v", err)
	}

	result, err := expr.Run(program, env)
	if err != nil {
		return fmt.Errorf("Trigger run error: %v", err)
	}

	if !isTruthy(result) && !dryrun {
		return nil
	}

	err = sendAlert(name, rule, oldData, newData, result, dryrun)
	if err != nil {
		return fmt.Errorf("Send alert error: %v", err)
	}
	return nil
}

func evaluateAlerts(oldData, newData map[string]interface{}, dryrun bool) {
	for name, rule := range alerts {
		evaluateAlert(name, rule, oldData, newData, dryrun)
	}
}

func isTruthy(v interface{}) bool {
	switch val := v.(type) {
	case bool:
		return val
	case nil:
		return false
	case string:
		return val != ""
	case []string:
		return len(val) > 0
	case []byte:
		return len(val) > 0
	case []any:
		return len(val) > 0
	case int, int64, float32, float64:
		return val != 0
	default:
		return true
	}
}

// ================= FAILURE HANDLING =================

func handleAlertFailure(name string, rule AlertRule, reason string) {
	msg := fmt.Sprintf(
		"**Alert error**\n**Name:** `%s`\n**Reason:** %s\n**Trigger:** `%s`\n**Template:** `%s`\n**Targets:** `%s`",
		name, reason, rule.Trigger, rule.Template, rule.Targets,
	)

	// Try sending to targets (fallback: all channels)
	targets := parseTargetsSafe(rule.Targets)

	for _, t := range targets {
		sendToTarget(t, msg)
	}
}

func parseTargetsSafe(targetTemplate string) []string {
	// fallback if template is broken
	if !strings.Contains(targetTemplate, "{{") {
		return parseTargets(targetTemplate)
	}
	return []string{"*.*.*"}
}

// ================= ALERT DELIVERY =================

func sendAlert(name string, rule AlertRule, oldData, newData map[string]interface{}, alertResult interface{}, dryrun bool) error {
	alertStatesMutex.Lock()
	if val, exists := alertStates[name]; exists && val == false {
		alertStatesMutex.Unlock()
		return nil
	}
	if _, exists := alertStates[name]; !exists {
		alertStates[name] = true
	}
	alertStatesMutex.Unlock()

	context := map[string]interface{}{
		"old":   oldData,
		"new":   newData,
		"alert": alertResult,
	}

	msg, err := executeTemplate(rule.Template, context)
	if err != nil {
		return fmt.Errorf("template error: %v", err)
	}

	targetStr, err := executeTemplate(rule.Targets, context)
	if err != nil {
		return fmt.Errorf("target template error: %v", err)
	}

	targets := parseTargets(targetStr)

	if dryrun {
		return nil
	}

	for _, t := range targets {
		msgID := sendToTargetAndTrack(t, msg)
		if msgID != "" {
			sentMessagesMutex.Lock()
			sentMessages[msgID] = name
			sentMessagesMutex.Unlock()
		}
	}

	return nil
}

func executeTemplate(tmplStr string, data interface{}) (string, error) {
	tmpl, err := template.New("tmpl").Parse(tmplStr)
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	err = tmpl.Execute(&buf, data)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(buf.String()), nil
}

func parseTargets(s string) []string {
	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ================= DISCORD =================

func sendToTarget(target string, msg string) {
	parts := strings.Split(target, ".")
	if len(parts) == 1 {
		session.ChannelMessageSend(target, msg)
		return
	}
	if len(parts) != 3 {
		return
	}

	for _, g := range session.State.Guilds {
		if !match(parts[0], g.Name, g.ID) {
			continue
		}

		channels, _ := session.GuildChannels(g.ID)

		for _, c := range channels {
			if c.Type != discordgo.ChannelTypeGuildText {
				continue
			}

			if match(parts[2], c.Name, c.ID) {
				session.ChannelMessageSend(c.ID, msg)
			}
		}
	}
}

func match(pattern, name, id string) bool {
	if strings.HasPrefix(pattern, "#") {
		return pattern[1:] == id
	}
	if pattern == "*" {
		return true
	}
	return strings.EqualFold(pattern, name)
}

func sendToTargetAndTrack(target string, msg string) string {
	parts := strings.Split(target, ".")
	if len(parts) == 1 {
		sentMsg, err := session.ChannelMessageSend(target, msg)
		if err != nil || sentMsg == nil {
			fmt.Println("Failed to send message:", err)
			return ""
		}
		return sentMsg.ID
	}
	if len(parts) != 3 {
		return ""
	}

	for _, g := range session.State.Guilds {
		if !match(parts[0], g.Name, g.ID) {
			continue
		}

		channels, _ := session.GuildChannels(g.ID)

		for _, c := range channels {
			if c.Type != discordgo.ChannelTypeGuildText {
				continue
			}

			if match(parts[2], c.Name, c.ID) {
				sentMsg, err := session.ChannelMessageSend(c.ID, msg)
				if err != nil || sentMsg == nil {
					fmt.Println("Failed to send message:", err)
					return ""
				}
				return sentMsg.ID
			}
		}
	}
	return ""
}

// ================= SLASH COMMANDS =================

var commands = []*discordgo.ApplicationCommand{
	{
		Name:        "endpoint",
		Description: "Add endpoint",
		Options: []*discordgo.ApplicationCommandOption{
			{Name: "name", Description: "Endpoint name", Type: discordgo.ApplicationCommandOptionString, Required: true},
			{Name: "url", Description: "Endpoint URL", Type: discordgo.ApplicationCommandOptionString, Required: true},
		},
	},
	{
		Name:        "alert",
		Description: "Add alert",
		Options: []*discordgo.ApplicationCommandOption{
			{Name: "name", Description: "Alert name", Type: discordgo.ApplicationCommandOptionString, Required: true},
			{Name: "trigger", Description: "Alert trigger", Type: discordgo.ApplicationCommandOptionString, Required: true},
			{Name: "template", Description: "Go template", Type: discordgo.ApplicationCommandOptionString, Required: true},
			{Name: "targets", Description: "Target template", Type: discordgo.ApplicationCommandOptionString, Required: false},
		},
	},
	{
		Name:        "data",
		Description: "Show current data from all endpoints",
	},
}

func registerCommands() {
	appID := session.State.User.ID

	existing, _ := session.ApplicationCommands(appID, "")
	for _, cmd := range existing {
		session.ApplicationCommandDelete(appID, "", cmd.ID)
	}

	for _, cmd := range commands {
		session.ApplicationCommandCreate(appID, "", cmd)
	}
}

func interactionHandler(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.Type != discordgo.InteractionApplicationCommand {
		return
	}

	switch i.ApplicationCommandData().Name {
	case "endpoint":
		handleAddEndpointSlash(s, i)
	case "alert":
		handleAddAlertSlash(s, i)
	case "data":
		handleDataSlash(s, i)
	}
}

func messageCreateHandler(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m.Author.ID == s.State.User.ID {
		return
	}

	msgContent := strings.ToLower(strings.TrimSpace(m.Content))
	if msgContent != "stop" {
		return
	}

	refVal := m.MessageReference
	if refVal == nil || refVal.MessageID == "" {
		return
	}

	targetMsg, err := session.ChannelMessage(refVal.ChannelID, refVal.MessageID)
	if err != nil || targetMsg == nil {
		return
	}

	if targetMsg.Author.ID != s.State.User.ID {
		return
	}

	sentMessagesMutex.Lock()
	alertName, exists := sentMessages[targetMsg.ID]
	sentMessagesMutex.Unlock()

	if !exists {
		return
	}

	alertStatesMutex.Lock()
	alertStates[alertName] = false
	alertStatesMutex.Unlock()

	s.ChannelMessageSend(m.ChannelID, fmt.Sprintf("Alert `%s` has been stopped", alertName))
}

// ================= COMMAND HANDLERS =================

func handleAddEndpointSlash(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.ApplicationCommandData()

	name := getStringOption(data, "name")
	url := getStringOption(data, "url")

	config.Endpoints[name] = url
	saveConfig()

	msg := fmt.Sprintf("**Endpoint added**\nName: `%s`\nURL: %s", name, url)
	respond(s, i, msg, false)
}

func handleAddAlertSlash(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.ApplicationCommandData()

	name := getStringOption(data, "name")
	triggerStr := getStringOption(data, "trigger")
	templateStr := getStringOption(data, "template")
	targets := getOptionalStringOption(data, "targets")

	if targets == "" {
		targets = i.ChannelID
	}

	alert := AlertRule{
		Trigger:  triggerStr,
		Template: templateStr,
		Targets:  targets,
	}

	// Check alert syntax for errors by sending a dry-run alert with current data
	err := evaluateAlert(name, alert, prevSnapshot, currSnapshot, true)
	if err != nil {
		respond(s, i, fmt.Sprintf("Alert syntax error: %v", err), true)
		return
	}

	alerts[name] = alert
	saveAlerts()

	msg := fmt.Sprintf(
		"**Alert added**\nName: `%s`\nExpr: ```%s```\nTemplate: ```%s```\nTargets: `%s`",
		name, triggerStr, templateStr, targets,
	)

	respond(s, i, msg, false)
}

func handleDataSlash(s *discordgo.Session, i *discordgo.InteractionCreate) {
	cacheMutex.Lock()
	defer cacheMutex.Unlock()

	data := map[string]interface{}{
		"old": prevSnapshot,
		"new": currSnapshot,
	}

	jsonBytes, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		respond(s, i, fmt.Sprintf("Error marshaling data: %v", err), true)
		return
	}

	msg := "```json\n" + string(jsonBytes) + "\n```"
	respond(s, i, msg, true)
}

// ================= HELPERS =================

func getStringOption(data discordgo.ApplicationCommandInteractionData, name string) string {
	for _, opt := range data.Options {
		if opt.Name == name {
			return opt.StringValue()
		}
	}
	return ""
}

func getOptionalStringOption(data discordgo.ApplicationCommandInteractionData, name string) string {
	for _, opt := range data.Options {
		if opt.Name == name {
			return opt.StringValue()
		}
	}
	return ""
}

func respond(s *discordgo.Session, i *discordgo.InteractionCreate, msg string, private bool) {
	if private {
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: msg,
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
	} else {
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: msg,
			},
		})
	}
}
