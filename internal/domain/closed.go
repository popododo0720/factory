package domain

// The closed types (Lifetime, TurnState, LoginState) are Go interfaces with
// value-receiver markers, so a pointer to a variant satisfies them too. Every
// rule reads them through these functions, which turn a pointer into its
// value, so a rule never depends on which of the two a caller built.

func lifetimeValue(l Lifetime) Lifetime {
	switch v := l.(type) {
	case *Standing:
		if v != nil {
			return *v
		}
		return nil
	case *OneTask:
		if v != nil {
			return *v
		}
		return nil
	}
	return l
}

func stateValue(s TurnState) TurnState {
	switch v := s.(type) {
	case *Queued:
		if v != nil {
			return *v
		}
		return nil
	case *Running:
		if v != nil {
			return *v
		}
		return nil
	case *Done:
		if v != nil {
			return *v
		}
		return nil
	}
	return s
}

func loginStateValue(s LoginState) LoginState {
	switch v := s.(type) {
	case *LoginReady:
		if v != nil {
			return *v
		}
		return nil
	case *LoginNeedsHuman:
		if v != nil {
			return *v
		}
		return nil
	case *LoginCooling:
		if v != nil {
			return *v
		}
		return nil
	}
	return s
}
