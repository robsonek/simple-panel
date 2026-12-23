package api

// OpServerStatus takes an empty object and returns a ServerStatus.
const OpServerStatus = "server.status"

// ServerStatus describes the server as a whole.
type ServerStatus struct {
	SSH      SSHStatus
	MemoryMB int // RAM of the server, 0 if it is not known
}

// SSHStatus says where the SSH server is and who can log in apart from users with
// a key. Both are possible until "simple-panel ssh confirm" has turned them off.
type SSHStatus struct {
	Passwords bool // whoever knows the password of a user
	Root      bool // root, in whatever way
	Port      int  // the lowest one, if there are several

	// Exceptions are settings that allow one of these for some connections, although
	// Passwords and Root only tell what holds for all others. Nobody can say for whom
	// they count: that can depend on the address of the client.
	Exceptions []string
	// Unclear means that the agent cannot tell whether there are Exceptions.
	Unclear bool
}
