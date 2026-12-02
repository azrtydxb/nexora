package kwrollout

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// migrateLogLines bounds the migrate log tail in a diagnosis.
const migrateLogLines = 20

// maxDiagnosisLine bounds one reported line.
const maxDiagnosisLine = 400

// diagnoseManagement collects a secret-safe account of why the management Deployment is not
// ready: pod status, every (init) container state, the last migrateLogLines lines of the
// migrate init container, and the Deployment conditions. It reads only these kubectl objects
// and never touches Helm output, which can carry Secret manifests. It is best effort: a read
// failure is reported as a line, never returned, so it cannot block a rollback.
func diagnoseManagement(ctx context.Context, execute func(context.Context, []byte, ...string) ([]byte, error)) string {
	var b strings.Builder
	line := func(format string, args ...any) {
		text := strings.NewReplacer("\n", " ", "\r", " ").Replace(fmt.Sprintf(format, args...))
		if len(text) > maxDiagnosisLine {
			text = text[:maxDiagnosisLine] + "..."
		}
		b.WriteString(text + "\n")
	}
	line("nexora-mgmt diagnosis (before any rollback):")

	type containerStatus struct {
		Name         string
		Ready        bool
		RestartCount int
		State        struct {
			Waiting    *struct{ Reason string }
			Running    *struct{ StartedAt string }
			Terminated *struct {
				Reason   string
				ExitCode int
			}
		}
	}
	var pods struct {
		Items []struct {
			Metadata kubeMetadata
			Status   struct {
				Phase                 string
				Reason                string
				Conditions            []struct{ Type, Status, Reason string }
				InitContainerStatuses []containerStatus
				ContainerStatuses     []containerStatus
			}
		}
	}
	data, err := execute(ctx, nil, "get", "pods", "-l", "app.kubernetes.io/name=nexora-mgmt,app.kubernetes.io/instance=nexora", "-o", "json")
	if err == nil {
		err = json.Unmarshal(data, &pods)
	}
	if err != nil {
		line("  pods: unreadable")
	}
	describe := func(c containerStatus) string {
		state := "unknown"
		switch {
		case c.State.Waiting != nil:
			state = "waiting(" + c.State.Waiting.Reason + ")"
		case c.State.Running != nil:
			state = "running since " + c.State.Running.StartedAt
		case c.State.Terminated != nil:
			state = fmt.Sprintf("terminated(%s, exit %d)", c.State.Terminated.Reason, c.State.Terminated.ExitCode)
		}
		return fmt.Sprintf("%s: %s ready=%t restarts=%d", c.Name, state, c.Ready, c.RestartCount)
	}
	for _, pod := range pods.Items {
		var unready []string
		for _, c := range pod.Status.Conditions {
			if c.Status != "True" {
				unready = append(unready, c.Type+"="+c.Status+reasonSuffix(c.Reason))
			}
		}
		line("  pod %s phase=%s%s unmet conditions: %v", pod.Metadata.Name, pod.Status.Phase, reasonSuffix(pod.Status.Reason), unready)
		for _, c := range pod.Status.InitContainerStatuses {
			line("    init container %s", describe(c))
		}
		for _, c := range pod.Status.ContainerStatuses {
			line("    container %s", describe(c))
		}
		logs, err := execute(ctx, nil, "logs", pod.Metadata.Name, "-c", "migrate", fmt.Sprintf("--tail=%d", migrateLogLines))
		if err != nil {
			line("    migrate logs: unavailable")
			continue
		}
		tail := strings.Split(strings.TrimRight(string(logs), "\n"), "\n")
		if len(tail) > migrateLogLines {
			tail = tail[len(tail)-migrateLogLines:]
		}
		if len(tail) == 1 && tail[0] == "" {
			line("    migrate logs: (empty; the container logged nothing)")
			continue
		}
		line("    migrate logs (last %d lines):", len(tail))
		for _, l := range tail {
			line("      | %s", l)
		}
	}
	if len(pods.Items) == 0 && err == nil {
		line("  no nexora-mgmt pods exist")
	}

	var deployment struct {
		Status struct {
			Conditions []struct{ Type, Status, Reason, Message string }
		}
	}
	data, err = execute(ctx, nil, "get", "deployment", "nexora-mgmt", "-o", "json")
	if err == nil {
		err = json.Unmarshal(data, &deployment)
	}
	if err != nil {
		line("  deployment nexora-mgmt: unreadable")
		return b.String()
	}
	conditions := deployment.Status.Conditions
	sort.SliceStable(conditions, func(i, j int) bool { return conditions[i].Type < conditions[j].Type })
	for _, c := range conditions {
		line("  deployment condition %s=%s reason=%s message=%s", c.Type, c.Status, c.Reason, c.Message)
	}
	return b.String()
}

func reasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return "(" + reason + ")"
}
