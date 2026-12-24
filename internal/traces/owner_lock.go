package traces

import "errors"

const ownerLockFile = ".owner.lock"

var errTraceStoreLocked = errors.New("store directory is locked by another owner")
