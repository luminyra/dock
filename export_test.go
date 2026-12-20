package dock

import "time"

// SetSessionClock replaces the clock of a store from NewMemorySessions.
func SetSessionClock(s SessionStore, now func() time.Time) { s.(*memorySessions).now = now }

// ReadLine is readLine, for tests of the stdio line reader.
var ReadLine = readLine
