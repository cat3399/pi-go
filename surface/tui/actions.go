package tui

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/llm"
	"github.com/cat3399/pi-go/internal/provider"
)

type inputActionKind uint8

const (
	inputActionDispatch inputActionKind = iota + 1
	inputActionQuit
	inputActionHelp
	inputActionNewSession
	inputActionOpenSession
	inputActionModelSelector
	inputActionSessionSelector
	inputActionThinkingSelector
	inputActionToolsSelector
	inputActionSettingsSelector
	inputActionExport
	inputActionImport
	inputActionTrust
	inputActionLogin
	inputActionLogout
	inputActionTreeSelector
	inputActionForkSelector
	inputActionClone
	inputActionEnvList
)

type inputAction struct {
	kind      inputActionKind
	command   application.Command
	sessionID string
	query     string
	path      string
}

func planInput(text string, state application.State, followUp bool) (inputAction, error) {
	return planRichInput(text, nil, state, followUp)
}

func planRichInput(text string, images []llm.ImageBlock, state application.State, followUp bool) (inputAction, error) {
	text = strings.TrimSpace(text)
	if text == "" && len(images) == 0 {
		return inputAction{}, errors.New("message is empty")
	}
	// A draft with attachments is always a prompt. Interpreting its text as a
	// local slash or shell command would silently discard the attached content.
	if len(images) != 0 {
		return promptInputAction(text, images, state, followUp), nil
	}
	if strings.HasPrefix(text, "!!") {
		command := strings.TrimSpace(strings.TrimPrefix(text, "!!"))
		if command == "" {
			return inputAction{}, errors.New("bash command is empty")
		}
		return inputAction{kind: inputActionDispatch, command: application.BashCommand{
			Command: command, ExcludeFromContext: true,
		}}, nil
	}
	if strings.HasPrefix(text, "!") {
		command := strings.TrimSpace(strings.TrimPrefix(text, "!"))
		if command == "" {
			return inputAction{}, errors.New("bash command is empty")
		}
		return inputAction{kind: inputActionDispatch, command: application.BashCommand{Command: command}}, nil
	}

	name, argument, slash := splitSlashCommand(text)
	if slash {
		switch name {
		case "quit", "exit":
			return inputAction{kind: inputActionQuit}, nil
		case "help", "hotkeys":
			return inputAction{kind: inputActionHelp}, nil
		case "new":
			if argument != "" {
				return inputAction{}, errors.New("usage: /new")
			}
			return inputAction{kind: inputActionNewSession}, nil
		case "resume":
			if argument == "" {
				return inputAction{kind: inputActionSessionSelector}, nil
			}
			return inputAction{kind: inputActionOpenSession, sessionID: argument}, nil
		case "tree":
			if argument != "" {
				return inputAction{}, errors.New("usage: /tree")
			}
			return inputAction{kind: inputActionTreeSelector}, nil
		case "fork":
			if argument != "" {
				return inputAction{}, errors.New("usage: /fork")
			}
			return inputAction{kind: inputActionForkSelector}, nil
		case "clone":
			if argument != "" {
				return inputAction{}, errors.New("usage: /clone")
			}
			return inputAction{kind: inputActionClone}, nil
		case "abort":
			return inputAction{kind: inputActionDispatch, command: application.AbortCommand{}}, nil
		case "reload":
			return inputAction{kind: inputActionDispatch, command: application.ReloadCommand{}}, nil
		case "compact":
			return inputAction{kind: inputActionDispatch, command: application.CompactCommand{CustomInstructions: argument}}, nil
		case "clear-queue", "dequeue":
			return inputAction{kind: inputActionDispatch, command: application.ClearQueueCommand{}}, nil
		case "name":
			if argument == "" {
				return inputAction{}, errors.New("usage: /name <session-name>")
			}
			return inputAction{kind: inputActionDispatch, command: application.SetSessionNameCommand{Name: argument}}, nil
		case "model":
			providerID, modelID, exact := strings.Cut(argument, "/")
			if exact && strings.TrimSpace(providerID) != "" && strings.TrimSpace(modelID) != "" {
				return inputAction{kind: inputActionDispatch, command: application.SetModelCommand{
					Provider: strings.TrimSpace(providerID), ModelID: strings.TrimSpace(modelID),
				}}, nil
			}
			return inputAction{kind: inputActionModelSelector, query: argument}, nil
		case "thinking":
			if argument == "" {
				return inputAction{kind: inputActionThinkingSelector}, nil
			}
			level := provider.ThinkingLevel(strings.TrimSpace(argument))
			if !level.Valid() {
				return inputAction{}, fmt.Errorf("invalid thinking level %q", argument)
			}
			return inputAction{kind: inputActionDispatch, command: application.SetThinkingLevelCommand{Level: level}}, nil
		case "env":
			if argument == "" {
				return inputAction{kind: inputActionEnvList}, nil
			}
			envID, cwd, envErr := parseSlashEnvArgs(argument)
			if envErr != nil {
				return inputAction{}, envErr
			}
			return inputAction{kind: inputActionDispatch, command: application.SwitchEnvironmentCommand{
				EnvironmentID: envID,
				CWD:           cwd,
			}}, nil
		case "settings":
			if argument != "" {
				return inputAction{}, errors.New("usage: /settings")
			}
			return inputAction{kind: inputActionSettingsSelector}, nil
		case "export":
			path, pathErr := slashPathArgument(argument)
			if pathErr != nil {
				return inputAction{}, pathErr
			}
			return inputAction{kind: inputActionExport, path: path}, nil
		case "import":
			path, pathErr := slashPathArgument(argument)
			if pathErr != nil {
				return inputAction{}, pathErr
			}
			if path == "" {
				return inputAction{}, errors.New("usage: /import <path.jsonl>")
			}
			return inputAction{kind: inputActionImport, path: path}, nil
		case "trust":
			if argument != "" {
				return inputAction{}, errors.New("usage: /trust")
			}
			return inputAction{kind: inputActionTrust}, nil
		case "login":
			return inputAction{kind: inputActionLogin, query: argument}, nil
		case "logout":
			return inputAction{kind: inputActionLogout, query: argument}, nil
		case "stats":
			return inputAction{kind: inputActionDispatch, command: application.GetSessionStatsCommand{}}, nil
		case "copy":
			return inputAction{kind: inputActionDispatch, command: application.GetLastAssistantTextCommand{}}, nil
		case "tools":
			if argument != "" {
				return inputAction{}, errors.New("usage: /tools")
			}
			return inputAction{kind: inputActionToolsSelector}, nil
		}
		// Unknown slash commands remain prompts: templates, skills, and future
		// extension commands are resolved by the transport-neutral core.
	}

	return promptInputAction(text, nil, state, followUp), nil
}

func slashPathArgument(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if value[0] != '\'' && value[0] != '"' {
		return value, nil
	}
	if len(value) < 2 || value[len(value)-1] != value[0] {
		return "", errors.New("path has an unmatched quote")
	}
	return value[1 : len(value)-1], nil
}

func parseSlashEnvArgs(argument string) (envID, cwd string, err error) {
	argument = strings.TrimSpace(argument)
	if argument == "" {
		return "", "", errors.New("usage: /env [env-id] [cwd]")
	}
	space := strings.IndexFunc(argument, unicode.IsSpace)
	if space < 0 {
		return argument, "", nil
	}
	envID = strings.TrimSpace(argument[:space])
	if envID == "" {
		return "", "", errors.New("usage: /env [env-id] [cwd]")
	}
	cwd, err = slashPathArgument(argument[space:])
	if err != nil {
		return "", "", err
	}
	return envID, cwd, nil
}

func promptInputAction(text string, images []llm.ImageBlock, state application.State, followUp bool) inputAction {
	behavior := agent.StreamingBehavior("")
	if state.IsStreaming || state.IsPromptRunning || state.IsCompacting {
		behavior = agent.StreamingSteer
		if followUp {
			behavior = agent.StreamingFollowUp
		}
	}
	return inputAction{kind: inputActionDispatch, command: application.PromptCommand{
		Message: text, Images: append([]llm.ImageBlock(nil), images...),
		StreamingBehavior: behavior, Source: agent.InputInteractive,
	}}
}

func splitSlashCommand(value string) (name, argument string, ok bool) {
	if !strings.HasPrefix(value, "/") || len(value) == 1 {
		return "", "", false
	}
	parts := strings.SplitN(value[1:], " ", 2)
	name = strings.ToLower(strings.TrimSpace(parts[0]))
	if len(parts) == 2 {
		argument = strings.TrimSpace(parts[1])
	}
	return name, argument, name != ""
}
