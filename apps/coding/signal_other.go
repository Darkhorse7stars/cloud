//go:build !unix

package coding

func signalName(int) string {
	return ""
}
