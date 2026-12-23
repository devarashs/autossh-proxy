package osutil

// Ownership says whether a process holds a listening port.
type Ownership int

const (
	// Unconfirmed means that this system gives no answer.
	Unconfirmed Ownership = iota
	Owned
	NotOwned
)
