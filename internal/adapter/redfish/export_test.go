package redfish

// ForgetTrees drops the captures this process has read, so the next twin reads them again as a
// new process does.
func ForgetTrees() {
	treeMu.Lock()
	defer treeMu.Unlock()
	treeCache = map[string]*tree{}
}
