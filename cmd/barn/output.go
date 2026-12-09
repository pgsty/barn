package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pgsty/barn/internal/activity"
	"github.com/pgsty/barn/internal/execx"
	"go.yaml.in/yaml/v4"
	"golang.org/x/term"
)

type outputFormat string

const (
	outputText outputFormat = "text"
	outputJSON outputFormat = "json"
	outputYAML outputFormat = "yaml"
)

type outputContext struct {
	format        outputFormat
	verbose       bool
	stdoutTTY     bool
	stderrTTY     bool
	stderrFile    bool
	color         bool
	mu            sync.Mutex
	stdoutBytes   int64
	writeErr      error
	active        *progress
	finalProgress bool
	columns       int
	rows          int
}

// commandFailure is the JSON shape of every failed command. Error is one of
// the closed classes in internal/failure (plus remote_exit for ssh/exec).
type commandFailure struct {
	Error       string         `json:"error"`
	Reason      string         `json:"reason,omitempty"`
	Message     string         `json:"message"`
	Next        string         `json:"next,omitempty"`
	OperationID string         `json:"operation_id,omitempty"`
	Command     *commandDetail `json:"command,omitempty"`
}

// commandDetail describes the external program a failure came from.
type commandDetail struct {
	Name       string   `json:"name"`
	Argv       []string `json:"argv"`
	ExitStatus int      `json:"exit_status"`
	Signal     string   `json:"signal,omitempty"`
	TimedOut   bool     `json:"timed_out,omitempty"`
	Stderr     string   `json:"stderr,omitempty"`
}

type outputWriter struct {
	io.Writer
	context *outputContext
	stderr  bool
}

func (writer *outputWriter) Write(data []byte) (int, error) {
	if writer.stderr && writer.context != nil {
		writer.context.mu.Lock()
		active := writer.context.active
		writer.context.mu.Unlock()
		if active != nil {
			return active.writeExternal(data)
		}
	}
	written, err := writer.Writer.Write(data)
	if writer.context != nil && !writer.stderr {
		writer.context.mu.Lock()
		if written > 0 {
			writer.context.stdoutBytes += int64(written)
		}
		if err != nil && writer.context.writeErr == nil {
			writer.context.writeErr = err
		}
		writer.context.mu.Unlock()
	}
	return written, err
}

func outputWriteError(writer io.Writer) error {
	state := outputContextFrom(writer)
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.writeErr
}

func structuredPayloadWritten(writer io.Writer) bool {
	state := outputContextFrom(writer)
	if state == nil {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.stdoutBytes > 0
}

func writerFile(writer io.Writer) (*os.File, bool) {
	for {
		switch value := writer.(type) {
		case *os.File:
			return value, true
		case *outputWriter:
			writer = value.Writer
		default:
			return nil, false
		}
	}
}

func writerTTY(writer io.Writer) bool {
	file, ok := writerFile(writer)
	return ok && term.IsTerminal(int(file.Fd()))
}

func outputContextFrom(writer io.Writer) *outputContext {
	if contextual, ok := writer.(*outputWriter); ok {
		return contextual.context
	}
	return nil
}

// rawWriter returns the original writer behind the presentation wrapper.
// Interactive child processes must receive the underlying *os.File so
// os/exec preserves terminal semantics instead of copying through a pipe.
func rawWriter(writer io.Writer) io.Writer {
	for {
		contextual, ok := writer.(*outputWriter)
		if !ok {
			return writer
		}
		writer = contextual.Writer
	}
}

func outputFormatFor(writer io.Writer) outputFormat {
	if state := outputContextFrom(writer); state != nil {
		return state.format
	}
	return outputText
}

func structuredOutput(writer io.Writer) bool {
	return outputFormatFor(writer) != outputText
}

func verboseOutput(writer io.Writer) bool {
	state := outputContextFrom(writer)
	return state != nil && state.verbose
}

// enableVerbose turns on diagnostics after argument preparation, for the
// forms only Cobra sees: a combined shorthand such as -nv, or a repeated -vv.
func enableVerbose(writer io.Writer) {
	if state := outputContextFrom(writer); state != nil {
		state.verbose = true
	}
}

func parseBooleanOption(argument, name string) (matched, enabled bool, err error) {
	if argument == name {
		return true, true, nil
	}
	prefix := name + "="
	if !strings.HasPrefix(argument, prefix) {
		return false, false, nil
	}
	switch strings.TrimPrefix(argument, prefix) {
	case "true":
		return true, true, nil
	case "false":
		return true, false, nil
	default:
		return true, false, fmt.Errorf("%s accepts only true or false", name)
	}
}

func rejectedPresentationAlias(argument string) bool {
	for _, alias := range []string{"-json", "-yaml", "-verbose", "--yml", "-yml"} {
		if argument == alias || strings.HasPrefix(argument, alias+"=") {
			return true
		}
	}
	return false
}

func applyFormatFlag(current outputFormat, fromCLI *bool, target, other outputFormat, flagName, otherFlag string, enabled bool) (outputFormat, error) {
	if enabled {
		if *fromCLI && current == other {
			return current, fmt.Errorf("%s conflicts with %s", flagName, otherFlag)
		}
		*fromCLI = true
		return target, nil
	}
	if current == target || (current != other && current != outputText) {
		*fromCLI = true
		return outputText, nil
	}
	return current, nil
}

// prepareOutput removes the cross-command presentation flags before the
// existing command-local flag parsers run. A literal -- ends presentation flag
// parsing so remote command arguments remain byte-for-byte untouched.
func prepareOutput(args []string, stdout, stderr io.Writer) ([]string, io.Writer, io.Writer, error) {
	clean := make([]string, 0, len(args))
	format := outputFormat(strings.ToLower(strings.TrimSpace(os.Getenv("BARN_OUTPUT"))))
	if format == "" {
		format = outputText
	}
	var verbose bool
	var verboseErr error
	if value := strings.TrimSpace(os.Getenv("BARN_VERBOSE")); value != "" {
		verbose, verboseErr = strconv.ParseBool(value)
	}
	formatFromCLI, help, passthrough := false, false, false
	values := commandFlagValues(args)
	for index, argument := range args {
		if values[index] || passthrough {
			clean = append(clean, argument)
			continue
		}
		if argument == "--" {
			passthrough = true
			clean = append(clean, argument)
			continue
		}
		if argument == "--help" || argument == "-h" || argument == "--help=true" || (argument == "help" && len(clean) == 0) {
			help = true
		}
		if rejectedPresentationAlias(argument) {
			return nil, stdout, stderr, fmt.Errorf("unsupported presentation flag %q; use --json, --yaml, or --verbose", argument)
		}
		if matched, enabled, err := parseBooleanOption(argument, "--json"); matched {
			if err != nil {
				return nil, stdout, stderr, err
			}
			if format, err = applyFormatFlag(format, &formatFromCLI, outputJSON, outputYAML, "--json", "--yaml", enabled); err != nil {
				return nil, stdout, stderr, err
			}
			continue
		}
		if matched, enabled, err := parseBooleanOption(argument, "--yaml"); matched {
			if err != nil {
				return nil, stdout, stderr, err
			}
			if format, err = applyFormatFlag(format, &formatFromCLI, outputYAML, outputJSON, "--yaml", "--json", enabled); err != nil {
				return nil, stdout, stderr, err
			}
			continue
		}
		if matched, enabled, err := parseBooleanOption(argument, "--verbose"); matched {
			if err != nil {
				return nil, stdout, stderr, err
			}
			verbose, verboseErr = enabled, nil
			continue
		}
		if matched, enabled, err := parseBooleanOption(argument, "-v"); matched {
			if err != nil {
				return nil, stdout, stderr, err
			}
			verbose, verboseErr = enabled, nil
			continue
		}
		clean = append(clean, argument)
	}
	if help {
		format, verbose, verboseErr = outputText, false, nil
	}
	switch format {
	case outputText, outputJSON, outputYAML:
	default:
		return nil, stdout, stderr, fmt.Errorf("BARN_OUTPUT must be text, json, or yaml, got %q", format)
	}
	if verboseErr != nil {
		return nil, stdout, stderr, fmt.Errorf("BARN_VERBOSE must be true or false, got %q", os.Getenv("BARN_VERBOSE"))
	}
	_, stderrFile := writerFile(stderr)
	state := &outputContext{
		format:     format,
		verbose:    verbose,
		stdoutTTY:  writerTTY(stdout),
		stderrTTY:  writerTTY(stderr),
		stderrFile: stderrFile,
		color:      os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb",
	}
	return clean, &outputWriter{Writer: stdout, context: state}, &outputWriter{Writer: stderr, context: state, stderr: true}, nil
}

func encodeYAMLDocument(buffer *bytes.Buffer, value any, separator bool) error {
	normalized, err := normalizeForYAML(value)
	if err != nil {
		return err
	}
	if separator {
		buffer.WriteString("---\n")
	}
	encoder := yaml.NewEncoder(buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(normalized); err != nil {
		return err
	}
	return encoder.Close()
}

func normalizeForYAML(value any) (any, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var normalized yaml.Node
	if err := yaml.Unmarshal(data, &normalized); err != nil {
		return nil, err
	}
	clearYAMLFlowStyle(&normalized)
	return &normalized, nil
}

func clearYAMLFlowStyle(node *yaml.Node) {
	if node == nil {
		return
	}
	node.Style = 0
	for _, child := range node.Content {
		clearYAMLFlowStyle(child)
	}
}

func encodeOutput(out io.Writer, value any) error {
	var buffer bytes.Buffer
	if outputFormatFor(out) == outputYAML {
		if err := encodeYAMLDocument(&buffer, value, false); err != nil {
			return err
		}
	} else {
		encoder := json.NewEncoder(&buffer)
		encoder.SetIndent("", "  ")
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(value); err != nil {
			return err
		}
	}
	_, err := io.Copy(out, &buffer)
	return err
}

func encodeJSON(out, errOut io.Writer, value any) int {
	if err := encodeOutput(out, value); err != nil {
		bestEffortf(errOut, "encode %s output: %v\n", outputFormatFor(out), err)
		return exitRuntime
	}
	return exitOK
}

// encodeStreamOutput writes one self-contained stream record. JSON streams are
// NDJSON; YAML streams use explicit document separators. Finite commands use
// encodeOutput and remain a single document.
func encodeStreamOutput(out io.Writer, value any) error {
	var buffer bytes.Buffer
	if outputFormatFor(out) == outputYAML {
		if err := encodeYAMLDocument(&buffer, value, true); err != nil {
			return err
		}
	} else if err := json.NewEncoder(&buffer).Encode(value); err != nil {
		return err
	}
	_, err := io.Copy(out, &buffer)
	return err
}

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
)

func writerColor(writer io.Writer) bool {
	contextual, ok := writer.(*outputWriter)
	if !ok || contextual.context == nil || !contextual.context.color {
		return false
	}
	if contextual.stderr {
		return contextual.context.stderrTTY
	}
	return contextual.context.format == outputText && contextual.context.stdoutTTY
}

func styled(writer io.Writer, style, text string) string {
	if !writerColor(writer) {
		return text
	}
	return style + text + ansiReset
}

// bestEffortf and bestEffortln are how every line of text output is written,
// diagnostics and results alike. A single line never decides an exit status:
// stdout failures are recorded by outputWriter and turned into exit 1 once,
// at the root boundary (renderCommandOutcome, executeCLI), so a lost result
// is still reported without every renderer carrying its own error plumbing.
// stderr decoration is genuinely best effort.
func bestEffortf(writer io.Writer, format string, arguments ...any) {
	_, _ = fmt.Fprintf(writer, format, arguments...)
}

func bestEffortln(writer io.Writer, arguments ...any) {
	_, _ = fmt.Fprintln(writer, arguments...)
}

func debugf(stderr io.Writer, format string, arguments ...any) {
	if !verboseOutput(stderr) {
		return
	}
	message := fmt.Sprintf(format, arguments...)
	bestEffortf(stderr, "%s %s\n", styled(stderr, ansiDim, "debug:"), message)
}

func infof(stderr io.Writer, format string, arguments ...any) {
	printResultSummary(stderr, "info", "info", fmt.Sprintf(format, arguments...))
}

// printResultSummary aligns the label with the table's first column. Status
// colors decorate readable text without adding symbols or indentation.
func printResultSummary(writer io.Writer, label, state, message string) {
	bestEffortf(writer, "%s %s\n", styled(writer, statusStyle(state), label+":"), message)
}

func warningf(stderr io.Writer, format string, arguments ...any) {
	message := strings.TrimSpace(fmt.Sprintf(format, arguments...))
	message = strings.TrimSpace(strings.TrimPrefix(message, "WARNING:"))
	message = strings.TrimSpace(strings.TrimPrefix(message, "warning:"))
	bestEffortf(stderr, "%s %s\n", styled(stderr, ansiYellow, "warning:"), message)
}

func errorf(stderr io.Writer, format string, arguments ...any) {
	message := strings.TrimSpace(fmt.Sprintf(format, arguments...))
	message = strings.TrimSpace(strings.TrimPrefix(message, "ERROR:"))
	message = strings.TrimSpace(strings.TrimPrefix(message, "error:"))
	bestEffortf(stderr, "%s %s\n", styled(stderr, ansiRed, "error:"), message)
}

func textField(writer io.Writer, width int, label string, value any) {
	label = strings.TrimSuffix(label, ":") + ":"
	padded := padDisplay(label, width)
	bestEffortf(writer, "%s %v\n", styled(writer, ansiDim, padded), value)
}

func statusStyle(value string) string {
	lower := strings.ToLower(value)
	style := ansiCyan
	switch {
	case lower == "restored", lower == "copied":
		style = ansiGreen
	case lower == "ok", lower == "ready", lower == "running", lower == "removed", lower == "purged", lower == "nuked", lower == "purged_residual", lower == "reaped_orphans", lower == "resized", lower == "unchanged", lower == "updated", lower == "installed", lower == "created", lower == "applied", lower == "cached", lower == "imported", lower == "verified", lower == "tracked", lower == "supported", lower == "exact", lower == "healthy", lower == "valid", lower == "active", lower == "checked", lower == "adjusted", lower == "within-threshold", strings.HasPrefix(lower, "success"):
		style = ansiGreen
	case lower == "error", lower == "fail", lower == "failed", lower == "invalid", lower == "missing", lower == "unsafe", lower == "unhealthy", lower == "conflict", lower == "source-conflict", lower == "orphaned", lower == "broken", strings.Contains(lower, "error"):
		style = ansiRed
	case lower == "untracked", lower == "warn", lower == "warning", lower == "stopped", lower == "residual", lower == "skipped", lower == "skipped-stopped", lower == "cancelled", lower == "degraded", lower == "deprecated", lower == "testing", lower == "unsupported", lower == "partial", lower == "blocked", lower == "limited", lower == "incomplete":
		style = ansiYellow
	}
	return style
}

func statusValue(writer io.Writer, value string) string {
	return styled(writer, statusStyle(value), value)
}

func styledCompletionMarker(writer io.Writer, marker string) string {
	var style string
	switch strings.TrimSpace(marker) {
	case "[DONE]":
		style = ansiGreen
	case "[FAILED]":
		style = ansiRed
	case "[CANCELLED]":
		style = ansiYellow
	default:
		return marker
	}
	return strings.Replace(marker, strings.TrimSpace(marker), styled(writer, style, strings.TrimSpace(marker)), 1)
}

// printTable renders one aligned table: a dim header row, then rows whose
// statusColumn cell is colored by its first word. Every table in the CLI uses
// this so columns line up the same way everywhere; pass statusColumn -1 for
// no coloring.
func printTable(writer io.Writer, header []string, rows [][]string, statusColumn int) {
	context := outputContextFrom(writer)
	terminal := writerTTY(writer)
	if context != nil {
		terminal = context.stdoutTTY && context.format == outputText
		if contextual, ok := writer.(*outputWriter); ok && contextual.stderr {
			terminal = context.stderrTTY && context.format == outputText
		}
	}
	// Result tables use the same compact columns as live progress. Keep full
	// details in redirected output, where there is no terminal width to fit.
	if terminal && len(header) > 0 {
		rows = cloneTableRows(rows)
		if header[0] == "NAME" {
			for _, row := range rows {
				if len(row) > 0 {
					row[0] = fitDisplay(row[0], progressNodeMaxWidth)
				}
			}
		}
		if header[len(header)-1] == "MESSAGE" {
			last := len(header) - 1
			base := 2 * last
			for column := 0; column < last; column++ {
				width := displayWidth(header[column])
				for _, row := range rows {
					if column < len(row) {
						width = max(width, displayWidth(row[column]))
					}
				}
				base += width
			}
			available := outputColumns(context, writer) - 1 - base
			if available < progressMessageMinWidth {
				header = header[:last]
				for index, row := range rows {
					if len(row) > last {
						rows[index] = row[:last]
					}
				}
			} else {
				for _, row := range rows {
					if len(row) > last {
						row[last] = fitDisplay(row[last], available)
					}
				}
			}
		}
	}
	widths := make([]int, len(header))
	for index, cell := range header {
		widths[index] = displayWidth(cell)
	}
	for _, row := range rows {
		for index, cell := range row {
			if index < len(widths) && displayWidth(cell) > widths[index] {
				widths[index] = displayWidth(cell)
			}
		}
	}
	total := max(0, 2*(len(widths)-1))
	for _, width := range widths {
		total += width
	}
	// Redirected tables retain their stable layout; narrow terminals use cards
	// so paths and recovery messages remain complete and can wrap naturally.
	if terminal && total > outputColumns(context, writer) {
		for rowIndex, row := range rows {
			if rowIndex > 0 {
				bestEffortln(writer)
			}
			for index, cell := range row {
				if index >= len(header) {
					break
				}
				if index == statusColumn {
					cell = statusValue(writer, cell)
				}
				textField(writer, 12, strings.ToLower(header[index]), cell)
			}
		}
		return
	}
	line := func(cells []string, colored bool) {
		parts := make([]string, 0, len(cells))
		for index, cell := range cells {
			padded := cell
			if index < len(cells)-1 {
				padded = padDisplay(cell, widths[index])
			}
			if index < len(header) && numericTableColumn(header[index]) {
				padded = strings.Repeat(" ", max(0, widths[index]-displayWidth(cell))) + cell
			}
			switch {
			case !colored:
				padded = styled(writer, ansiDim, padded)
			case index == statusColumn && cell != "":
				padded = styled(writer, statusStyle(strings.Fields(cell)[0]), padded)
			}
			parts = append(parts, padded)
		}
		bestEffortln(writer, strings.TrimRight(strings.Join(parts, "  "), " "))
	}
	line(header, false)
	for _, row := range rows {
		line(row, true)
	}
}

func cloneTableRows(rows [][]string) [][]string {
	result := make([][]string, len(rows))
	for index, row := range rows {
		result[index] = append([]string(nil), row...)
	}
	return result
}

func numericTableColumn(header string) bool {
	switch header {
	case "CPU", "CPUS", "MEMORY", "SIZE", "PORT", "PID", "BYTES", "COUNT":
		return true
	default:
		return false
	}
}

const terminalProgressBarWidth = 20

// progressBar is determinate when a byte total exists and a bouncing segment
// otherwise. The indeterminate form never invents a percentage for package
// managers such as Homebrew, which do not expose a stable total-work API.
func progressBar(current, total int64, width int, elapsed time.Duration) string {
	if width < 4 {
		width = 4
	}
	if total > 0 {
		if current < 0 {
			current = 0
		}
		if current > total {
			current = total
		}
		filled := int(float64(current) / float64(total) * float64(width))
		if filled >= width {
			return "[" + strings.Repeat("=", width) + "]"
		}
		return "[" + strings.Repeat("=", filled) + ">" + strings.Repeat(".", width-filled-1) + "]"
	}
	segment := 4
	travel := width - segment
	step := int(elapsed / (250 * time.Millisecond))
	cycle := travel * 2
	position := 0
	if cycle > 0 {
		position = step % cycle
		if position > travel {
			position = cycle - position
		}
	}
	return "[" + strings.Repeat(".", position) + strings.Repeat("=", segment) + strings.Repeat(".", width-position-segment) + "]"
}

func progressBytes(value int64) string {
	if value < 0 {
		value = 0
	}
	const unit = int64(1024)
	if value < unit {
		return fmt.Sprintf("%d B", value)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	amount := float64(value)
	index := -1
	for amount >= 1024 && index < len(units)-1 {
		amount /= 1024
		index++
	}
	return fmt.Sprintf("%.1f %s", amount, units[index])
}

func progressSource(source string) string {
	parsed, err := url.Parse(source)
	if err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") {
		parsed.User = nil
		parsed.RawQuery = ""
		parsed.Fragment = ""
		source = parsed.String()
	}
	return strings.TrimSpace(source)
}

func formatActivity(event activity.Event, now time.Time) string {
	message := strings.TrimSpace(event.Message)
	if source := progressSource(event.Source); source != "" {
		message += " from " + source
	}
	if event.TotalBytes > 0 || event.CurrentBytes > 0 {
		parts := make([]string, 0, 4)
		if event.TotalBytes > 0 {
			parts = append(parts, fmt.Sprintf("%s / %s (%.1f%%)", progressBytes(event.CurrentBytes), progressBytes(event.TotalBytes), 100*float64(event.CurrentBytes)/float64(event.TotalBytes)))
		} else {
			parts = append(parts, progressBytes(event.CurrentBytes))
		}
		if !event.StartedAt.IsZero() {
			elapsed := now.Sub(event.StartedAt)
			if elapsed >= 500*time.Millisecond && event.CurrentBytes > event.StartBytes {
				rate := float64(event.CurrentBytes-event.StartBytes) / elapsed.Seconds()
				parts = append(parts, progressBytes(int64(rate))+"/s")
				if !event.Done && event.TotalBytes > event.CurrentBytes && rate > 0 {
					eta := time.Duration(float64(event.TotalBytes-event.CurrentBytes) / rate * float64(time.Second))
					parts = append(parts, "ETA "+eta.Round(time.Second).String())
				}
			}
		}
		if message != "" {
			message += "; "
		}
		message += strings.Join(parts, ", ")
	}
	return strings.TrimSpace(message)
}

func lifecycleMessage(command string) string {
	switch command {
	case "up":
		return "Preparing, starting, and configuring SSH for the deployment"
	case "start":
		return "Starting the deployment"
	case "stop":
		return "Stopping the deployment"
	case "restart":
		return "Restarting the deployment"
	case "resize":
		return "Applying CPU/memory changes and root growth"
	case "reload":
		return "Stopping, re-reading the inventory, and converging the deployment"
	case "recreate":
		return "Recreating the deployment"
	case "destroy":
		return "Destroying owned deployment resources"
	case "purge":
		return "Purging the complete deployment"
	default:
		return "Running " + command
	}
}

// logTextWriter renders Barn's JSONL event and QEMU records as one readable
// line each; the serial console and any non-record line pass through intact.
// The recorded QEMU argv is shown only with --verbose.
type logTextWriter struct {
	out     io.Writer
	render  bool
	pending []byte
}

func newLogTextWriter(out io.Writer, source string) *logTextWriter {
	return &logTextWriter{out: out, render: source == "events" || source == "qemu"}
}

func (w *logTextWriter) Write(data []byte) (int, error) {
	if !w.render {
		return w.out.Write(data)
	}
	w.pending = append(w.pending, data...)
	for {
		end := bytes.IndexByte(w.pending, '\n')
		if end < 0 {
			return len(data), nil
		}
		w.writeLine(w.pending[:end])
		w.pending = w.pending[end+1:]
	}
}

// Flush renders a final line that has no trailing newline.
func (w *logTextWriter) Flush() {
	if len(w.pending) != 0 {
		w.writeLine(w.pending)
		w.pending = nil
	}
}

func (w *logTextWriter) writeLine(line []byte) {
	var record struct {
		Time    time.Time `json:"time"`
		Level   string    `json:"level"`
		Action  string    `json:"action"`
		Phase   string    `json:"phase"`
		Message string    `json:"message"`
		Argv    []string  `json:"argv"`
	}
	if json.Unmarshal(line, &record) != nil || record.Time.IsZero() {
		bestEffortf(w.out, "%s\n", line)
		return
	}
	text := record.Time.Local().Format("2006-01-02 15:04:05") + " " + record.Level + " " + record.Action
	if record.Phase != "" {
		text += " " + record.Phase
	}
	if record.Message != "" {
		text += ": " + record.Message
	}
	bestEffortf(w.out, "%s\n", text)
	if len(record.Argv) != 0 && verboseOutput(w.out) {
		bestEffortf(w.out, "    %s\n", execx.Display(record.Argv[0], record.Argv[1:]...))
	}
}
