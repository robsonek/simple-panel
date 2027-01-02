package texts

// NamesIn returns what a language takes for names in a message of the agent, also within its causes.
func (l *Language) NamesIn(message string) []string { return l.namesIn(fromAgent{words: message}) }

func (l *Language) namesIn(a fromAgent) (names []string) {
	for _, one := range l.hears(a) {
		for i := 1; i < len(one.pairs); i += 2 {
			switch value := one.pairs[i].(type) {
			case fromAgent:
				names = append(names, l.namesIn(value)...)
			case string:
				names = append(names, value)
			}
		}
	}
	return names
}
