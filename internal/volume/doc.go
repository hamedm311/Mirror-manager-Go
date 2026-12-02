// Package volume checks the identity and free space of the filesystems that
// hold mirrors, so a sync never writes into an unmounted mountpoint directory
// (which would fill the root filesystem) or onto the wrong disk.
//
// Mount identity comes from /proc/self/mountinfo, not from comparing st_dev of
// the mountpoint and its parent: mountinfo also recognises bind mounts and
// same-device mounts, reports nested mounts below the mountpoint, and is
// injectable for tests. The filesystem UUID is resolved through the
// /dev/disk/by-uuid symlinks, matching the mount's source device either by
// resolved path (handles /dev/mapper/* -> ../dm-N) or by block-device
// major:minor.
//
// Preflight runs before every sync (rsync and script profiles alike) and
// returns an *Error whose Kind is one of ErrOutsideVolume, ErrNotMounted,
// ErrWrongFilesystem, ErrDestMissing or ErrLowSpace (use errors.Is).
// Sample is the monitoring counterpart used for the volumes table and
// volume_samples. Defaults such as min_free (50G) are applied by the config
// loader; a zero MinFree here means no floor.
package volume
