// Package v1alpha1 holds the admission webhooks for agreements.miloapis.com.
//
// The webhooks guard the integrity of agreement records: they set the fields
// only the server may set, refuse records that don't match the revision they
// name, and refuse deleting history. They read through the API server rather
// than a cache, so a check never acts on a stale view of revisions or
// memberships.
package v1alpha1
