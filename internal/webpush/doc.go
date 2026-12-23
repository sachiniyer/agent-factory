// Package webpush sends Web Push messages (#8796) with the standard library
// only: RFC 8291 message encryption, RFC 8292 VAPID authentication, and an
// outbound client that refuses to reach anything but a public address.
//
// A subscription's endpoint and keys, and the VAPID private key, are secrets.
// Nothing in this package puts them in an error, and callers must not log
// them either: a device is named by Subscription.Label.
package webpush
