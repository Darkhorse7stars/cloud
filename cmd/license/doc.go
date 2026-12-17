// Command license fails the build when code we ship is under a license that cannot
// ship under Apache-2.0, MIT or BSD terms.
//
// It reads two things and nothing else.
//
// The first is the module graph of the packages given (default ./...): every
// module that supplies at least one linked package, the license text at that
// module's root, and a verdict. AGPL, SSPL, BUSL, GPL and LGPL are denied: they
// fail the build. A module whose license file is absent or unrecognized, or that is
// under the Lux Ecosystem License (which restricts commercial use outside its own
// ecosystem), is not copyleft and does not fail the build, but it is printed on
// every run as REVIEW so that nobody has to go looking for it.
//
// The headers of the files of every linked package are read too: a module whose license
// file says MIT can hold a file whose header says it is free software under the GNU
// Lesser General Public License, and the license file does not see it. A header counts
// when it grants the license, not when it mentions it. The verdict names how many files
// and the first.
//
// The second is the repository's own tracked files: a file that carries the title
// of the AGPL (or an SPDX tag naming it) is a file we copied from a project we
// cannot ship, and it is denied wherever it sits.
//
// An exception for a denied module is a line in the allow file (default
// license.allow at the module root): `<module path> <reason>`. The reason is
// required. An allowed module is still printed, marked, so a standing exception
// stays visible in every run.
//
// Exit 0: nothing denied. Exit 1: something denied. Exit 2: the tool could not
// answer (go list failed, a module directory is missing).
package main
