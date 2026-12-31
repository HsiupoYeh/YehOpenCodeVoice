package app

import "github.com/lxn/walk"

// newFocusSink creates an invisible, permanently checked checkbox. It must be
// created before any other focusable child of a tab page: when walk switches
// tabs it focuses the first focusable descendant, and because a CheckBox does
// not implement SetTextSelection, the text controls on the page are not
// selected automatically.
func newFocusSink(parent walk.Container) (*walk.CheckBox, error) {
	sink, err := walk.NewCheckBox(parent)
	if err != nil {
		return nil, err
	}
	_ = sink.SetText("")
	sink.SetCheckState(walk.CheckChecked)
	sink.CheckStateChanged().Attach(func() {
		if sink.CheckState() != walk.CheckChecked {
			sink.SetCheckState(walk.CheckChecked)
		}
	})
	// Keep it visible, enabled and tabbable so walk selects it, but clamp it
	// to a single pixel so it is effectively invisible.
	if err := sink.SetMinMaxSize(walk.Size{}, walk.Size{Width: 1, Height: 1}); err != nil {
		return nil, err
	}
	return sink, nil
}
