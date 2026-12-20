package capacity

import "time"

// SetStorageDeadline bounds the storage read by d until the returned function
// is called.
func SetStorageDeadline(d time.Duration) (restore func()) {
	previous := storageDeadline
	storageDeadline = d
	return func() { storageDeadline = previous }
}
