package main

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/pgsty/barn/internal/config"
	"github.com/pgsty/barn/internal/spec"
)

// Non-MiB sizes retain their exact byte count rather than a rounded GiB label.
func compactSpec(cpu int, memory int64) string {
	if cpu <= 0 || memory <= 0 {
		return "-"
	}
	if memory%(1<<20) != 0 {
		return fmt.Sprintf("%dc%db", cpu, memory)
	}
	return strconv.Itoa(cpu) + "c" + strconv.FormatFloat(float64(memory/(1<<20))/1024, 'f', -1, 64) + "g"
}

func resourceInputSources(resources []config.ResourceResolution, inputSources map[string]string, nodes []string) []config.ResourceResolution {
	var result []config.ResourceResolution
	for _, resource := range resources {
		if len(nodes) != 0 && !slices.Contains(nodes, resource.Node) {
			continue
		}
		resource.Sources = maps.Clone(resource.Sources)
		if resource.Sources == nil {
			resource.Sources = make(map[string]string)
		}
		for key, source := range inputSources {
			resource.Sources[key] = source
		}
		result = append(result, resource)
	}
	return result
}

func applyStateResources(resolved spec.Resolved, nodes []string, input vmInputs) (spec.Resolved, []config.ResourceResolution, error) {
	if input.Resources.Scale != nil {
		return resolved, nil, fmt.Errorf("--scale or BARN_SCALE requires an inventory with base resources; pass -f <file>")
	}
	resolved.Nodes = slices.Clone(resolved.Nodes)
	var resources []config.ResourceResolution
	for index := range resolved.Nodes {
		node := &resolved.Nodes[index]
		if len(nodes) != 0 && !slices.Contains(nodes, node.Name) {
			continue
		}
		sources := make(map[string]string)
		for _, name := range []string{"cpu", "mem", "disk", "scale", "image", "arch"} {
			sources[name] = "applied state"
		}
		value, err := config.ResolveResources(config.ResourceResolution{Node: node.Name, CPU: int64(node.CPUs), Memory: node.Memory, Scale: 1, Disk: node.RootDisk, Sources: sources}, input.Resources)
		if err != nil {
			return resolved, nil, err
		}
		node.CPUs, node.Memory, node.RootDisk = int(value.EffectiveCPU), value.EffectiveMemory, value.Disk
		resources = append(resources, value)
	}
	return resolved, resourceInputSources(resources, input.Sources, nodes), nil
}

func printSpecificationTable(out io.Writer, resolved spec.Resolved, nodes []string) {
	var rows [][]string
	for _, node := range resolved.Nodes {
		if len(nodes) != 0 && !slices.Contains(nodes, node.Name) {
			continue
		}
		rows = append(rows, []string{node.Name, node.Address, compactSpec(node.CPUs, node.Memory), planSize(node.RootDisk)})
	}
	if len(rows) > 0 {
		printTable(out, []string{"NAME", "ADDRESS", "SPEC", "ROOT"}, rows, -1)
	}
}

func printResourceCalculations(out io.Writer, resources []config.ResourceResolution) {
	for _, resource := range resources {
		if resource.Scale == 1 && !verboseOutput(out) {
			continue
		}
		textField(out, 12, "resources", fmt.Sprintf("%s: %s × %d = %s (cpu: %s; mem: %s; scale: %s)", resource.Node,
			compactSpec(int(resource.CPU), resource.Memory), resource.Scale, compactSpec(int(resource.EffectiveCPU), resource.EffectiveMemory),
			resource.Sources["cpu"], resource.Sources["mem"], resource.Sources["scale"]))
	}
}

func printResourceOverrides(out io.Writer, input vmInputs) {
	for _, field := range input.fields() {
		if field.name == "image" || field.name == "arch" || *field.value == "" {
			continue
		}
		textField(out, 10, field.name, *field.value+" ("+strings.TrimSpace(input.Sources[field.name])+")")
	}
}
