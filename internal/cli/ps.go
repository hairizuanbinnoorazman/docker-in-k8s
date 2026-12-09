package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"text/template"
	"text/template/parse"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

type psRow struct {
	ID, Image, Command, CreatedAt, RunningFor, Status, State, Ports, Names, Labels string
	labels                                                                         map[string]string
	header                                                                         bool
}

func (r psRow) Label(key string) string {
	if r.header {
		return strings.ToUpper(key)
	}
	return r.labels[key]
}

type psFilter struct {
	key, value string
	pattern    *regexp.Regexp
	code       int64
	boundary   time.Time
}

func parsePSFilters(values []string) ([]psFilter, error) {
	filters := make([]psFilter, 0, len(values))
	anchors := map[string]bool{}
	for _, value := range values {
		key, operand, found := strings.Cut(value, "=")
		if !found || operand == "" {
			return nil, fmt.Errorf("filter must be KEY=VALUE: %q", value)
		}
		if key == "before" || key == "since" {
			if anchors[key] {
				return nil, fmt.Errorf("ps filter %q accepts only one container reference", key)
			}
			anchors[key] = true
		}
		filter := psFilter{key: key, value: operand}
		switch key {
		case "id", "label", "before", "since":
		case "name":
			pattern, err := regexp.Compile(operand)
			if err != nil {
				return nil, fmt.Errorf("name filter: %w", err)
			}
			filter.pattern = pattern
		case "status":
			switch operand {
			case "created", "running", "exited", "paused", "restarting", "removing", "dead", "pending", "stopping", "updating", "publisherror":
			default:
				return nil, fmt.Errorf("invalid status filter %q", operand)
			}
		case "exited":
			code, err := strconv.ParseInt(operand, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("exited filter must be an integer: %q", operand)
			}
			filter.code = code
		default:
			return nil, fmt.Errorf("unsupported ps filter %q", key)
		}
		filters = append(filters, filter)
	}
	return filters, nil
}

func newPSCommand(opts *options) *cobra.Command {
	var all, quiet, latest, noTrunc bool
	var format string
	var values []string
	var last int
	cmd := &cobra.Command{Use: "ps", Short: "List logical containers", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		filters, err := parsePSFilters(values)
		if err != nil {
			return err
		}
		if last < -1 {
			return fmt.Errorf("--last must be -1 or nonnegative")
		}
		if latest && cmd.Flags().Changed("last") {
			return fmt.Errorf("choose either --latest or --last")
		}
		if quiet && cmd.Flags().Changed("format") {
			return fmt.Errorf("choose either --quiet or --format")
		}
		if latest {
			last = 1
		}
		showAll := all || last > 0
		for _, filter := range filters {
			if filter.key == "status" {
				showAll = true
			}
		}
		table := format == "" || strings.HasPrefix(format, "table ") || format == "table"
		source := format
		if format == "" || format == "table" {
			source = "{{.ID}}\t{{.Image}}\t{{.Command}}\t{{.RunningFor}}\t{{.Status}}\t{{.Ports}}\t{{.Names}}"
		} else if table {
			source = strings.TrimPrefix(format, "table ")
		}
		var tmpl *template.Template
		if !quiet && format != "json" {
			tmpl, err = template.New("ps").Option("missingkey=error").Funcs(template.FuncMap{
				"json": func(value any) (string, error) { data, err := json.Marshal(value); return string(data), err },
				"join": strings.Join, "lower": strings.ToLower, "upper": strings.ToUpper,
			}).Parse(source)
			if err != nil {
				return fmt.Errorf("ps format: %w", err)
			}
		}
		if tmpl != nil {
			for _, associated := range tmpl.Templates() {
				expandPSTextEscapes(associated.Tree.Root)
			}
		}
		list, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).List(cmd.Context(), metav1.ListOptions{LabelSelector: api.ManagedByLabel + "=" + api.ManagedByValue})
		if err != nil {
			return err
		}
		for i := range filters {
			if filters[i].key == "before" || filters[i].key == "since" {
				var reference *unstructured.Unstructured
				for j := range list.Items {
					if list.Items[j].GetName() == filters[i].value {
						reference = &list.Items[j]
						break
					}
				}
				if reference == nil {
					for j := range list.Items {
						if strings.HasPrefix(api.Status(&list.Items[j]).ID, filters[i].value) {
							if reference != nil {
								return fmt.Errorf("container ID prefix %q is ambiguous", filters[i].value)
							}
							reference = &list.Items[j]
						}
					}
				}
				if reference == nil {
					return fmt.Errorf("no such container: %s", filters[i].value)
				}
				filters[i].boundary = reference.GetCreationTimestamp().Time
			}
		}
		sort.SliceStable(list.Items, func(i, j int) bool {
			a, b := list.Items[i].GetCreationTimestamp().Time, list.Items[j].GetCreationTimestamp().Time
			if a.Equal(b) {
				return list.Items[i].GetName() < list.Items[j].GetName()
			}
			return a.After(b)
		})
		rows := make([]psRow, 0, len(list.Items))
		now := time.Now()
		for i := range list.Items {
			obj := &list.Items[i]
			spec, err := api.Spec(obj)
			if err != nil {
				return err
			}
			phase := api.Status(obj).Phase
			if phase == "" && spec.DesiredState == "Created" {
				phase = "Created"
			}
			state := inspectionStatus(phase)
			if !obj.GetDeletionTimestamp().IsZero() {
				state = "removing"
			}
			if !showAll && state != "running" && state != "restarting" {
				continue
			}
			if !matchesPSFilters(obj, state, filters) {
				continue
			}
			status := api.Status(obj)
			status.Phase = phase
			command := append(append([]string{}, spec.Command...), spec.Args...)
			rendered := "<image default>"
			if len(command) > 0 {
				rendered = strconv.Quote(strings.Join(command, " "))
			}
			if !noTrunc {
				if characters := []rune(rendered); len(characters) > 20 {
					rendered = string(characters[:17]) + "..."
				}
			}
			labels := obj.GetLabels()
			keys := make([]string, 0, len(labels))
			for key := range labels {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			labelValues := make([]string, 0, len(keys))
			for _, key := range keys {
				labelValues = append(labelValues, key+"="+labels[key])
			}
			rows = append(rows, psRow{ID: status.ID, Image: spec.Image, Command: rendered, CreatedAt: obj.GetCreationTimestamp().UTC().Format("2006-01-02 15:04:05 -0700 MST"), RunningFor: humanDuration(now.Sub(obj.GetCreationTimestamp().Time)), Status: displayStatus(status), State: state, Ports: publishedSummary(spec), Names: obj.GetName(), Labels: strings.Join(labelValues, ","), labels: labels})
			if last > 0 && len(rows) >= last {
				break
			}
		}
		var output bytes.Buffer
		if quiet {
			for _, row := range rows {
				fmt.Fprintln(&output, row.ID)
			}
		} else if format == "json" {
			for _, row := range rows {
				if err := json.NewEncoder(&output).Encode(row); err != nil {
					return err
				}
			}
		} else {
			var writer interface{ Write([]byte) (int, error) } = &output
			var tabs *tabwriter.Writer
			if table {
				tabs = tabwriter.NewWriter(&output, 0, 4, 2, ' ', 0)
				writer = tabs
				header := psRow{ID: "CONTAINER ID", Image: "IMAGE", Command: "COMMAND", CreatedAt: "CREATED AT", RunningFor: "CREATED", Status: "STATUS", State: "STATE", Ports: "PORTS", Names: "NAMES", Labels: "LABELS", header: true}
				if err := tmpl.Execute(writer, header); err != nil {
					return fmt.Errorf("ps format: %w", err)
				}
				fmt.Fprintln(writer)
			}
			for _, row := range rows {
				if err := tmpl.Execute(writer, row); err != nil {
					return fmt.Errorf("ps format: %w", err)
				}
				fmt.Fprintln(writer)
			}
			if tabs != nil {
				if err := tabs.Flush(); err != nil {
					return err
				}
			}
		}
		_, err = output.WriteTo(opts.out)
		return err
	}}
	cmd.Flags().BoolVarP(&all, "all", "a", false, "show all containers")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "show only logical container IDs")
	cmd.Flags().StringArrayVarP(&values, "filter", "f", nil, "filter by id, name, status, exited, label, before or since")
	cmd.Flags().StringVar(&format, "format", "", "Go template, table TEMPLATE, or json")
	cmd.Flags().IntVarP(&last, "last", "n", -1, "show last n created containers, including stopped (-1 means unlimited)")
	cmd.Flags().BoolVarP(&latest, "latest", "l", false, "show the latest created container")
	cmd.Flags().BoolVar(&noTrunc, "no-trunc", false, "do not truncate requested command text (logical IDs remain 12 characters)")
	return cmd
}

func matchesPSFilters(obj *unstructured.Unstructured, state string, filters []psFilter) bool {
	groups := map[string]bool{}
	for _, filter := range filters {
		match := false
		switch filter.key {
		case "name":
			match = filter.pattern.MatchString("/"+obj.GetName()) || filter.pattern.MatchString(obj.GetName())
		case "id":
			match = strings.HasPrefix(api.Status(obj).ID, filter.value)
		case "status":
			match = state == filter.value
		case "exited":
			status := api.Status(obj)
			match = state == "exited" && status.HasExitCode && status.ExitCode == filter.code
		case "label":
			key, value, hasValue := strings.Cut(filter.value, "=")
			actual, present := obj.GetLabels()[key]
			if !present || (hasValue && actual != value) {
				return false
			}
			continue
		case "before":
			match = obj.GetCreationTimestamp().Time.Before(filter.boundary)
		case "since":
			match = obj.GetCreationTimestamp().Time.After(filter.boundary)
		}
		groups[filter.key] = groups[filter.key] || match
	}
	for _, match := range groups {
		if !match {
			return false
		}
	}
	return true
}

func parseContainerLabels(values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	labels := map[string]string{}
	for _, entry := range values {
		key, value, _ := strings.Cut(entry, "=")
		if key == api.ManagedByLabel || strings.HasPrefix(key, "dockube.io/") {
			return nil, fmt.Errorf("label %q is reserved for dockube", key)
		}
		if problems := validation.IsQualifiedName(key); len(problems) > 0 {
			return nil, fmt.Errorf("invalid Kubernetes label key %q: %s", key, strings.Join(problems, ", "))
		}
		if problems := validation.IsValidLabelValue(value); len(problems) > 0 {
			return nil, fmt.Errorf("invalid Kubernetes label value for %q: %s", key, strings.Join(problems, ", "))
		}
		labels[key] = value
	}
	return labels, nil
}

func expandPSTextEscapes(node parse.Node) {
	switch node := node.(type) {
	case *parse.ListNode:
		if node != nil {
			for _, child := range node.Nodes {
				expandPSTextEscapes(child)
			}
		}
	case *parse.TextNode:
		node.Text = []byte(strings.NewReplacer(`\t`, "\t", `\n`, "\n", `\r`, "\r").Replace(string(node.Text)))
	case *parse.IfNode:
		expandPSTextEscapes(node.List)
		expandPSTextEscapes(node.ElseList)
	case *parse.RangeNode:
		expandPSTextEscapes(node.List)
		expandPSTextEscapes(node.ElseList)
	case *parse.WithNode:
		expandPSTextEscapes(node.List)
		expandPSTextEscapes(node.ElseList)
	}
}
