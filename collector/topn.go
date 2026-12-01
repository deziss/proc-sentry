package collector

// SelectTopN returns the union of top-N processes across CPU, Memory, DiskRead and
// DiskWrite, keyed by PID. At most 4*topN unique processes are returned, and only
// processes with a non-zero value for the ranking dimension are included.
//
// The collector itself uses rankDimensions, which additionally records ranks; this
// wrapper exists so the winner set can be computed and tested on its own.
func SelectTopN(list []*Process, topN int) map[int]*Process {
	_, union, _ := rankDimensions(list, topN)
	winners := make(map[int]*Process, len(union))
	for _, p := range union {
		winners[p.PID] = p
	}
	return winners
}
