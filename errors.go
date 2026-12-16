package scree

import "errors"

var (
	// ErrCorrupt reports malformed or inconsistent storage contents.
	ErrCorrupt = errors.New("scree: corrupt store")

	// ErrNotFormatted reports a device without a Scree volume: its primary
	// superblock is erased and its backup holds no valid one, which is what
	// blank flash and an interrupted Format leave. Mount never formats; a
	// caller that sees this error may call Format.
	ErrNotFormatted = errors.New("scree: not formatted")

	// ErrAuthenticationFailed reports authenticated storage verification failure.
	ErrAuthenticationFailed = errors.New("scree: authentication failed")

	// ErrNoSpace reports that no writable storage space is available.
	ErrNoSpace = errors.New("scree: no space left")

	// ErrReadOnly reports that a write operation was attempted on a read-only store.
	ErrReadOnly = errors.New("scree: read-only store")

	// ErrUnsupportedFormat reports an unsupported on-flash format or feature flag.
	ErrUnsupportedFormat = errors.New("scree: unsupported format")

	// ErrNotFound reports that a requested namespace or entry does not exist.
	ErrNotFound = errors.New("scree: not found")

	// ErrClosed reports a call on a closed store.
	ErrClosed = errors.New("scree: store closed")

	// ErrInvalidArgument reports an argument that cannot be stored, such as
	// an empty name or a record too large for a journal unit.
	ErrInvalidArgument = errors.New("scree: invalid argument")
)

// errUnverified marks a failed write whose outcome could not be read back, so
// the store cannot tell what the device holds.
var errUnverified = errors.New("scree: outcome of a failed write unknown")
