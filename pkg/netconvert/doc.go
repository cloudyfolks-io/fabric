// Package netconvert makes the objects of the public network API from the objects of the
// engine of an earlier release, so that the controllers of the public API adopt what runs.
//
// The conversion is offline. It reads a directory of objects and writes another one, with
// the status that holds the names, addresses and VRF ids that are live. It deletes nothing:
// Apply creates, and Cleanup, a last separate step, removes the kinds that are gone.
package netconvert
