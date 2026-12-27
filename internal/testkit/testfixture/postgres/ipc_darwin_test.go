package postgresfixture

import "testing"

func TestDarwinIPCInventory(t *testing.T) {
	const header = "IPC status from <running system> as of Tue Dec  1 03:03:43 PST 2026\n" +
		"T     ID     KEY        MODE       OWNER    GROUP  CREATOR   CGROUP NATTCH  SEGSZ  CPID  LPID   ATIME    DTIME    CTIME\n" +
		"Shared Memory:\n"
	const record = "m 17 0xFFFFFFFF --rw------- fixture staff another wheel 2 56 321 322 3:03:43 3:03:43 3:03:43\n"
	rows, err := parseDarwinInventory(header + record)
	want := ipcSegment{ipcIdentity: ipcIdentity{key: 0xffffffff, creator: 321}, owner: fixtureOwner, attachments: 2}
	if err != nil || len(rows) != 1 || rows[17] != want {
		t.Fatalf("inventory = %v, %v; want ID 17 with %+v", rows, err, want)
	}
	if rows, err := parseDarwinInventory(header); err != nil || len(rows) != 0 {
		t.Fatalf("empty shared memory inventory = %v, %v", rows, err)
	}
	for _, malformed := range []string{"", header + "m 17 0x1\n", header + record + record, header + "ipcs: sysctlbyname: Operation not permitted\n"} {
		if rows, err := parseDarwinInventory(malformed); err == nil {
			t.Fatalf("accepted malformed inventory %q as %v", malformed, rows)
		}
	}
}
