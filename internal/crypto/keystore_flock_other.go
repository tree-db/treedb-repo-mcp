//go:build !unix

package crypto

func lockKeyStoreFile(string) (func(), error) {
	return func() {}, nil
}
