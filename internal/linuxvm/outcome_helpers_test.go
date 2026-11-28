package linuxvm

import "context"

func prepareAll(ctx context.Context, config prepareOptions, concurrency int) []prepareOutcome {
	names := make([]string, 0, len(config.Resolved.Nodes))
	for _, node := range config.Resolved.Nodes {
		names = append(names, node.Name)
	}
	return prepareSelected(ctx, config, names, concurrency)
}

func readyNames(outcomes []startOutcome) []string {
	result := make([]string, 0, len(outcomes))
	for _, outcome := range outcomes {
		if outcome.Ready {
			result = append(result, outcome.Node)
		}
	}
	return result
}

func runningNames(outcomes []startOutcome) []string {
	result := make([]string, 0, len(outcomes))
	for _, outcome := range outcomes {
		if outcome.Running {
			result = append(result, outcome.Node)
		}
	}
	return result
}

func stoppedNames(outcomes []stopOutcome) []string {
	result := make([]string, 0, len(outcomes))
	for _, outcome := range outcomes {
		if outcome.Stopped {
			result = append(result, outcome.Node)
		}
	}
	return result
}
