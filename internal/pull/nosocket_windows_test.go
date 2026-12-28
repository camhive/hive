package pull

import "syscall"

// The numbers of Winsock's documentation.
var ownErrors = []error{
	syscall.Errno(10024), // WSAEMFILE
	syscall.Errno(10048), // WSAEADDRINUSE
	syscall.Errno(10049), // WSAEADDRNOTAVAIL
	syscall.Errno(10055), // WSAENOBUFS
}
