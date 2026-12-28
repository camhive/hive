package pull

import "golang.org/x/sys/windows"

// noSocketErrors are the Hive's own lack of sockets, buffers or ports, as Winsock says
// it: syscall.EMFILE and the like are values that Go made up and no call returns. Go binds
// to a wildcard address before it connects, and then the connect may be what says that the
// port is in use (Microsoft's pages on ConnectEx and connect).
var noSocketErrors = []error{windows.WSAEMFILE, windows.WSAENOBUFS, windows.WSAEADDRNOTAVAIL, windows.WSAEADDRINUSE}
