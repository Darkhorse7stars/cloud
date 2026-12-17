package confine

// Profile is the macOS sandbox profile: everything is allowed except the network,
// and the network keeps unix sockets, which is the session and the plugin's own
// listener.
const Profile = `(version 1)
(allow default)
(deny network*)
(allow network* (local unix-socket) (remote unix-socket))
`
