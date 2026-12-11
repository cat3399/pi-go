package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/application"
)

// Keep the native argument parser and execution path intact. All native
// options consume one value, including prompt text that looks like a flag.
func (c CommandLine) runTask(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var backend, resume string
	rest := make([]string, 0, len(args))
	fail := func(err error) int { fmt.Fprintln(stderr, "pi-go:", err); return app.ExitFailure }
	for i := 0; i < len(args); i++ {
		name := args[i]
		switch name {
		case "--backend", "--resume":
			value := &backend
			if name == "--resume" {
				value = &resume
			}
			if *value != "" || i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fail(fmt.Errorf("%s requires a single value", name))
			}
			i++
			*value = args[i]
		default:
			rest = append(rest, name)
			if i+1 < len(args) {
				i++
				rest = append(rest, args[i])
			}
		}
	}
	config := c.productionConfig()
	native := backend == "native" || backend == "pi-go"
	if resume == "" && (native || backend == "") {
		return app.RunProduction(ctx, config, rest, stdout, stderr)
	}
	service, err := application.NewService(application.ServiceOptions{Context: ctx, Production: config, AttachExternalSession: AttachExternalSession})
	if err != nil {
		return fail(err)
	}
	defer service.Close(context.Background())
	if resume != "" {
		list, err := service.ListSessions()
		if err != nil {
			return fail(err)
		}
		found := false
		for _, info := range list {
			if info.ID != resume {
				continue
			}
			found = true
			if native && info.Backend != "" || backend != "" && !native && info.Backend != backend {
				return fail(errors.New("会话后端已锁定"))
			}
			if info.Backend == "" {
				return app.RunProduction(ctx, config, append(rest, "--session", info.Path), stdout, stderr)
			}
			backend = info.Backend
			break
		}
		if !found {
			return fail(fmt.Errorf("找不到会话 %s", resume))
		}
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	model := fs.String("model", "", "Agent model ID")
	var prompt string
	fs.StringVar(&prompt, "p", "", "task")
	fs.StringVar(&prompt, "print", "", "task")
	if err := fs.Parse(rest); err != nil {
		return app.ExitFailure
	}
	if strings.TrimSpace(prompt) == "" || fs.NArg() != 0 {
		return fail(errors.New("an explicit -p prompt is required"))
	}
	id := resume
	if id == "" {
		state, err := service.NewSession(ctx, application.NewSessionOptions{Backend: backend, ModelID: *model, CWD: service.DefaultCWD()})
		if err != nil {
			return fail(err)
		}
		id = state.SessionID
	} else if *model != "" {
		_, err = service.Dispatch(ctx, id, application.SetModelCommand{Provider: backend, ModelID: *model})
		if err != nil {
			return fail(err)
		}
	}
	fmt.Fprintln(stderr, "session:", id)
	events, err := service.SubscribeReadEvents(application.ReadEventOptions{})
	if err != nil {
		return fail(err)
	}
	defer events.Close()
	result, err := service.Dispatch(ctx, id, application.PromptCommand{Message: prompt})
	if err != nil {
		return fail(err)
	}
	op := result.(application.PromptStartedResult).OperationID
	for {
		select {
		case <-ctx.Done():
			return 130
		case event, ok := <-events.Events:
			if !ok {
				return fail(errors.New("任务事件流已关闭"))
			}
			end, ok := event.Value.(application.OperationEvent)
			if !ok || event.SessionID != id || end.OperationID != op {
				continue
			}
			if end.Status == application.OperationFailed {
				return fail(errors.New(end.Error))
			}
			if end.StopReason == "cancelled" {
				return 130
			}
			if end.StopReason != "end_turn" {
				return fail(fmt.Errorf("Agent stopped: %s", end.StopReason))
			}
			response, err := service.Dispatch(ctx, id, application.GetLastAssistantTextCommand{})
			if err != nil {
				return fail(err)
			}
			text := response.(application.GetLastAssistantTextResult).Text
			if text == nil || *text == "" {
				return fail(errors.New("Agent 结束本轮但未返回回答，请查看会话记录"))
			}
			if _, err = fmt.Fprintln(stdout, *text); err != nil {
				return fail(err)
			}
			return app.ExitSuccess
		}
	}
}
