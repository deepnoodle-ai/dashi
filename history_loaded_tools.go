package dashi

import (
	"slices"

	"github.com/deepnoodle-ai/dashi/llm"
)

// loadedToolsOf returns the names a loaded-tools message holds, or nil when
// m is not one.
func loadedToolsOf(m llm.Message) []string {
	if len(m.Content) == 1 && m.Content[0].Kind == llm.ContentLoadedTools {
		return m.Content[0].LoadedTools
	}
	return nil
}

// historyLoadedTools returns the set the last loaded-tools message in
// history names: the last one wins.
func historyLoadedTools(history []llm.Message) []string {
	if i := lastLoadedToolsIndex(history); i >= 0 {
		return slices.Clone(loadedToolsOf(history[i]))
	}
	return nil
}

// lastLoadedToolsIndex returns the index of the last loaded-tools message
// in history, or -1 when it has none.
func lastLoadedToolsIndex(history []llm.Message) int {
	for i, m := range slices.Backward(history) {
		if loadedToolsOf(m) != nil {
			return i
		}
	}
	return -1
}

// turnLoadedTools returns the deferred tools loaded by the end of t, or by
// the stop that ended it: the set its loaded-tools message holds.
func turnLoadedTools(t Turn) ([]string, error) {
	state, err := replay(t)
	if err != nil {
		return nil, err
	}
	if state.Stop.Ended {
		t.Steps = t.Steps[:endedLength(t.Steps, state.Stop)]
		if state, err = replay(t); err != nil {
			return nil, err
		}
	}
	return slices.Clone(state.loadedTools), nil
}
