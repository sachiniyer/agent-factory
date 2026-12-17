package ui

import "github.com/sachiniyer/agent-factory/keys"

// newInstanceOptions returns the naming-form hints with each optional field's slot
// reading "… ✓" once that field holds a non-default value: "initial prompt ✓" once
// the pending prompt holds text (#1936), "backend ✓" once a backend other than the
// repo default is picked (#1933), "account ✓" once the create is scoped to a
// registered account rather than the ambient identity (#3844). Every one of those
// overlays is modal, so the status bar is the only surface that can tell the user
// what is attached before they press Enter.
func (m *Menu) newInstanceOptions() []keys.KeyName {
	if !m.namingHasPrompt && !m.namingHasBackend && !m.namingHasAccount && !m.namingInPlace {
		return newInstanceMenuOptions
	}
	opts := make([]keys.KeyName, len(newInstanceMenuOptions))
	copy(opts, newInstanceMenuOptions)
	for i, name := range opts {
		if name == keys.KeySetPrompt && m.namingHasPrompt {
			opts[i] = keys.KeyEditPrompt
		}
		if name == keys.KeySetBackend && m.namingHasBackend {
			opts[i] = keys.KeyEditBackend
		}
		if name == keys.KeySetAccount && m.namingHasAccount {
			opts[i] = keys.KeyEditAccount
		}
		if name == keys.KeySetInPlace && m.namingInPlace {
			opts[i] = keys.KeyEditInPlace
		}
	}
	return opts
}

// SetNamingHasPrompt records whether the session being named carries a
// non-empty initial prompt, and rebuilds the hints if that changed.
func (m *Menu) SetNamingHasPrompt(has bool) {
	if m.namingHasPrompt == has {
		return
	}
	m.namingHasPrompt = has
	m.updateOptions()
}

// SetNamingBackend records whether the session being named carries an explicitly
// picked backend (rather than the repo default), and rebuilds the hints if that
// changed. Same purpose as SetNamingHasPrompt: the picker is modal, so the bar is
// the only confirmation that the create is going somewhere other than the default
// (#1933).
func (m *Menu) SetNamingBackend(picked bool) {
	if m.namingHasBackend == picked {
		return
	}
	m.namingHasBackend = picked
	m.updateOptions()
}

// SetNamingAccount records whether the session being named is scoped to a
// registered credential account (rather than the ambient identity), and rebuilds
// the hints if that changed. Same purpose as the two above, and the stakes are
// higher: the account field decides WHICH identity's quota the session spends,
// and its picker is modal, so this bar is the only thing that says so before
// Enter (#3844).
func (m *Menu) SetNamingAccount(picked bool) {
	if m.namingHasAccount == picked {
		return
	}
	m.namingHasAccount = picked
	m.updateOptions()
}

// SetNamingInPlace records whether the session being named will run in the
// project's own checkout (#8449), and rebuilds the hints if that changed. The
// toggle has no overlay of its own, so the bar is where it stays visible until
// Enter.
func (m *Menu) SetNamingInPlace(on bool) {
	if m.namingInPlace == on {
		return
	}
	m.namingInPlace = on
	m.updateOptions()
}
