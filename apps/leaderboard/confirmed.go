// confirmed.go — WHICH ORGS THE BOARDS MAY NAME.
//
// An org is on a public board only when someone in it proved an address to IAM:
// at least one live person it owns whose email is verified. A signup nobody
// confirmed is not a builder, so it is no one's rank and no row, star or count.
// The word is IAM's: DirectoryUser.Verified is the person's emailVerified bit, read
// as the directory carries it, never settled here. Service accounts, applications
// and barred people prove nothing for an org.

package leaderboard

import "hanzo.ai/cloud/client"

// confirmed is the orgs of dir that hold a verified person.
func confirmed(dir *client.Directory) map[string]bool {
	out := map[string]bool{}
	for _, u := range dir.Users {
		if u.Owner != "" && u.Verified && !u.Forbidden && (u.Type == "" || u.Type == "normal-user") {
			out[u.Owner] = true
		}
	}
	return out
}
