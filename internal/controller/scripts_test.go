package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const sofiaTwoProfiles = "                     Name\t   Type\t                                      Data\tState\n" +
	"=================================================================================================\n" +
	"                  backend\tprofile\t             sip:mod_sofia@172.18.0.6:5080\tRUNNING (0)\n" +
	"                   trunks\tprofile\t             sip:mod_sofia@172.18.0.6:5060\tRUNNING (0)\n" +
	"=================================================================================================\n" +
	"2 profiles 0 aliases\n"

const fsReady = "UP 0 years, 0 days, 0 hours, 1 minute, 2 seconds\nFreeSWITCH (Version 1.10.10) is ready\n"

// runScript runs one of the operator's probe scripts with a fake fs_cli that prints status and sofia for
// "status" and "sofia status".
func runScript(t *testing.T, name, status, sofia string, env ...string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	for file, body := range map[string]string{startupScriptName: startupScript, readyScriptName: readyScript, liveScriptName: liveScript} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	for file, body := range map[string]string{"status.out": status, "sofia.out": sofia} {
		if err := os.WriteFile(filepath.Join(bin, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The command is fs_cli's last argument; FAKE_ARGS, when set, collects every call's arguments. FAKE_MISS, when
	// set, names a file the first call creates, answering nothing. A bgapi reload answers at once, and FreeSWITCH's
	// global variable (a file in FAKE_STATE, or bin) gets its output in the background once FAKE_GATE exists (when
	// set): "<id> <deprecation line>\n+OK acl reloaded", or with FAKE_RELOAD_FAILS a -ERR, and with FAKE_RELOAD_QUIET
	// no deprecation line, so +OK follows the id.
	fake := "#!/bin/sh\nfor a; do last=$a; done\n[ -n \"$FAKE_ARGS\" ] && echo \"$*\" >>\"$FAKE_ARGS\"\n" +
		"if [ -n \"$FAKE_MISS\" ] && [ ! -e \"$FAKE_MISS\" ]; then : >\"$FAKE_MISS\"; exit 1; fi\n" +
		"state=${FAKE_STATE:-'" + bin + "'}\ncase \"$last\" in\n  status) cat '" + bin + "/status.out' ;;\n  'sofia status') cat '" + bin + "/sofia.out' ;;\n" +
		"  'global_getvar freeswitch_operator_reload_'*) cat \"$state/${last#* }\" 2>/dev/null || echo '-ERR no reply' ;;\n" +
		"  'global_setvar freeswitch_operator_reload_'*=) v=${last#* }; rm -f \"$state/${v%=}\"; echo +OK ;;\n" +
		"  'bgapi expand global_setvar freeswitch_operator_reload_'*'${reloadacl(reloadxml)}')\n" +
		"    v=${last#bgapi expand global_setvar }; v=${v%%=*}; id=${last#*=}; id=${id%% *}\n" +
		"    r='+OK acl reloaded'; [ -n \"$FAKE_RELOAD_FAILS\" ] && r='-ERR [broken]'\n" +
		"    [ -z \"$FAKE_RELOAD_QUIET\" ] && r=\"This option is deprecated, we now always reloadxml.\n$r\"\n" +
		"    ( n=0; while [ -n \"$FAKE_GATE\" ] && [ ! -e \"$FAKE_GATE\" ] && [ $n -lt 200 ]; do sleep 0.1; n=$((n+1)); done\n" +
		"      printf '%s %s\\n' \"$id\" \"$r\" >\"$state/$v\" ) </dev/null >/dev/null 2>&1 &\n" +
		"    echo '+OK Job-UUID: 1' ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "fs_cli"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", filepath.Join(dir, name))
	// Readiness needs the operator's list of Kamailio's addresses; by default it has one, already loaded.
	sources, loaded := filepath.Join(bin, "kamailio-sources"), filepath.Join(bin, "kamailio-sources-loaded")
	for _, f := range []string{sources, loaded} {
		if err := os.WriteFile(f, []byte("10.0.0.5"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FS_KAMAILIO_SOURCES_FILE=" + sources, "FS_KAMAILIO_SOURCES_LOADED=" + loaded}, env...)
	out, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); ok {
		return exit.ExitCode(), string(out)
	} else if err != nil {
		t.Fatal(err)
	}
	return 0, string(out)
}

func TestStartupScript(t *testing.T) {
	cases := []struct {
		name, status, sofia, port string
		want                      int
		says                      string
	}{
		{"profile on the SIP port", fsReady, sofiaTwoProfiles, "5060", 0, ""},
		{"profile on another port only", fsReady, sofiaTwoProfiles, "5070", 1, "no SIP profile running on port 5070"},
		{"port is a suffix of another", fsReady, sofiaTwoProfiles, "060", 1, "no SIP profile"},
		{"no profiles (empty sip_profiles)", fsReady, "0 profiles 0 aliases\n", "5060", 1, "no SIP profile"},
		{"profile not running", fsReady, strings.ReplaceAll(sofiaTwoProfiles, "RUNNING (0)", "DOWN"), "5060", 1, "no SIP profile"},
		{"FreeSWITCH not ready", "FreeSWITCH is starting\n", sofiaTwoProfiles, "5060", 1, "not ready"},
		{"fs_cli silent", "", "", "5060", 1, "not ready"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := runScript(t, startupScriptName, c.status, c.sofia, "FS_SIP_PORT="+c.port)
			if code != c.want || !strings.Contains(out, c.says) {
				t.Fatalf("exit %d (want %d), output %q (want %q)", code, c.want, out, c.says)
			}
		})
	}
}

func TestReadyScriptRunsTheStartupChecks(t *testing.T) {
	if code, out := runScript(t, readyScriptName, fsReady, sofiaTwoProfiles, "FS_SIP_PORT=5060"); code != 0 {
		t.Fatalf("healthy node not ready: %d %q", code, out)
	}
	if code, out := runScript(t, readyScriptName, fsReady, "0 profiles 0 aliases\n", "FS_SIP_PORT=5060"); code == 0 || !strings.Contains(out, "no SIP profile") {
		t.Fatalf("a node without its profile must not be ready: %d %q", code, out)
	}
	if _, err := os.Stat(externalAddrFile); err == nil {
		t.Skip(externalAddrFile + " exists here")
	}
	if code, out := runScript(t, readyScriptName, fsReady, sofiaTwoProfiles, "FS_SIP_PORT=5060", "FS_REQUIRE_EXTERNAL_ADDRESS=true"); code == 0 || !strings.Contains(out, "external address") {
		t.Fatalf("a required external address must be checked first: %d %q", code, out)
	}
}

// Readiness waits for the operator's list of Kamailio's addresses, and reloads FreeSWITCH's ACLs once for each
// change to it: a pod isn't ready on a list it hasn't loaded.
func TestReadyScriptLoadsKamailiosAddresses(t *testing.T) {
	dir := t.TempDir()
	sources, loaded, args := filepath.Join(dir, "sources"), filepath.Join(dir, "loaded"), filepath.Join(dir, "args")
	ready := readyWithReloads(t, dir, sources, loaded, args)
	if code, out := ready(); code == 0 || !strings.Contains(out, "Kamailio") {
		t.Fatalf("no list yet: exit %d %q", code, out)
	}
	if err := os.WriteFile(sources, []byte("10.0.0.5\n10.0.0.6"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := ready("FAKE_RELOAD_QUIET=1"); code != 0 || reloads(args) != 1 {
		t.Fatalf("new list, +OK right after the id: exit %d %q, %d reloads", code, out, reloads(args))
	}
	if code, out := ready(); code != 0 || reloads(args) != 1 {
		t.Fatalf("same list: exit %d %q, %d reloads, want no more", code, out, reloads(args))
	}
	if err := os.WriteFile(sources, []byte("10.0.0.7"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := ready(); code != 0 || reloads(args) != 2 {
		t.Fatalf("changed list: exit %d %q, %d reloads", code, out, reloads(args))
	}
}

// A reload slower than the probe's timeout isn't issued again by the probes that wait for it, and the node turns
// ready once it lands.
func TestReadyScriptWaitsOutASlowReload(t *testing.T) {
	dir := t.TempDir()
	sources, loaded, args, gate := filepath.Join(dir, "sources"), filepath.Join(dir, "loaded"), filepath.Join(dir, "args"),
		filepath.Join(dir, "landed")
	if err := os.WriteFile(sources, []byte("10.0.0.5"), 0o644); err != nil {
		t.Fatal(err)
	}
	ready := readyWithReloads(t, dir, sources, loaded, args)
	start := time.Now()
	for i := range 2 {
		if code, out := ready("FAKE_GATE=" + gate); code == 0 || !strings.Contains(out, "still reloading") {
			t.Fatalf("probe %d with the reload in flight: exit %d %q", i+1, code, out)
		}
	}
	if took := time.Since(start); took <= time.Duration(probeTimeoutSeconds)*time.Second {
		t.Fatalf("the reload was in flight for only %s, not longer than the probe's timeout", took)
	}
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if code, out := ready("FAKE_GATE=" + gate); code != 0 || reloads(args) != 1 {
		t.Fatalf("reload landed: exit %d %q, %d reloads, want 1", code, out, reloads(args))
	}
}

// A list that changes while its reload is in flight is reloaded at once, and the node turns ready on the newer
// reload's answer even when the older reload finishes last.
func TestReadyScriptReloadsAListChangedMidReload(t *testing.T) {
	dir := t.TempDir()
	sources, loaded, args := filepath.Join(dir, "sources"), filepath.Join(dir, "loaded"), filepath.Join(dir, "args")
	first, second := filepath.Join(dir, "first-landed"), filepath.Join(dir, "second-landed")
	write := func(f, body string) {
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(sources, "10.0.0.5")
	ready := readyWithReloads(t, dir, sources, loaded, args)
	if code, out := ready("FAKE_GATE=" + first); code == 0 || !strings.Contains(out, "still reloading") {
		t.Fatalf("first list in flight: exit %d %q", code, out)
	}
	time.Sleep(time.Second) // ids are seconds
	write(sources, "10.0.0.6")
	if code, out := ready("FAKE_GATE=" + second); code == 0 || !strings.Contains(out, "still reloading") || reloads(args) != 2 {
		t.Fatalf("changed list in flight: exit %d %q, %d reloads", code, out, reloads(args))
	}
	write(second, "")
	time.Sleep(300 * time.Millisecond)
	write(first, "")
	time.Sleep(300 * time.Millisecond)
	if code, out := ready(); code != 0 || reloads(args) != 2 {
		t.Fatalf("both landed, the first last: exit %d %q, %d reloads", code, out, reloads(args))
	}
}

// A reload that fails never records the list as loaded: each probe says why and issues it again.
func TestReadyScriptRetriesAFailedReload(t *testing.T) {
	dir := t.TempDir()
	sources, loaded, args := filepath.Join(dir, "sources"), filepath.Join(dir, "loaded"), filepath.Join(dir, "args")
	if err := os.WriteFile(sources, []byte("10.0.0.5"), 0o644); err != nil {
		t.Fatal(err)
	}
	ready := readyWithReloads(t, dir, sources, loaded, args)
	for i := range 2 {
		if code, out := ready("FAKE_RELOAD_FAILS=1"); code == 0 || !strings.Contains(out, "failed: -ERR [broken]") ||
			reloads(args) != i+1 {
			t.Fatalf("probe %d with a failing reload: exit %d %q, %d reloads", i+1, code, out, reloads(args))
		}
	}
	if _, err := os.Stat(loaded); err == nil {
		t.Fatal("a failed reload recorded the list as loaded")
	}
	if code, out := ready(); code != 0 || reloads(args) != 3 {
		t.Fatalf("reload fixed: exit %d %q, %d reloads", code, out, reloads(args))
	}
}

// readyWithReloads runs the ready script on the given list and loaded copy, keeping FreeSWITCH's global variable
// across runs in dir and collecting fs_cli's calls in args.
func readyWithReloads(t *testing.T, dir, sources, loaded, args string) func(...string) (int, string) {
	return func(extra ...string) (int, string) {
		return runScript(t, readyScriptName, fsReady, sofiaTwoProfiles, append([]string{"FS_SIP_PORT=5060",
			"FS_KAMAILIO_SOURCES_FILE=" + sources, "FS_KAMAILIO_SOURCES_LOADED=" + loaded, "FAKE_ARGS=" + args,
			"FAKE_STATE=" + dir}, extra...)...)
	}
}

// reloads counts the reloads issued to the fake fs_cli.
func reloads(args string) int {
	b, _ := os.ReadFile(args)
	return strings.Count(string(b), "bgapi")
}

// One slow or lost fs_cli answer doesn't fail readiness, which fails on one failed check (so a drain takes the pod
// out at once), and each call is bounded to fit the probe's timeout.
func TestReadyScriptRidesOutAMissedAnswer(t *testing.T) {
	dir := t.TempDir()
	args := filepath.Join(dir, "args")
	code, out := runScript(t, readyScriptName, fsReady, sofiaTwoProfiles, "FS_SIP_PORT=5060",
		"FAKE_MISS="+filepath.Join(dir, "missed"), "FAKE_ARGS="+args)
	if code != 0 {
		t.Fatalf("one missed answer: exit %d %q", code, out)
	}
	calls, _ := os.ReadFile(args)
	if lines := strings.Split(strings.TrimSpace(string(calls)), "\n"); len(lines) != 3 || !strings.Contains(lines[0], "-T 300 -t 1200") {
		t.Fatalf("fs_cli calls %q", calls)
	}
}

func TestDrainWaitsForAStartingFreeSWITCH(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "draining")
	script := strings.ReplaceAll(drainScript, drainMarker, marker)
	if err := os.WriteFile(filepath.Join(dir, "drain.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// Not ready for the first two status calls, then ready; after the pause, one call leg, then none. The core db
	// keeps a row for a call long gone, which the drain must not wait for. Every command is logged.
	fake := `#!/bin/sh
d='` + dir + `'
echo "$*" >> "$d/log"
case "$*" in
  *"-x status")
    n=$(cat "$d/n" 2>/dev/null || echo 0); echo $((n + 1)) > "$d/n"
    if [ "$n" -lt 2 ]; then exit 1; fi
    echo "FreeSWITCH (Version 1.10.10) is ready"
    if [ "$n" -eq 3 ]; then legs=1; else legs=0; fi
    echo "$legs session(s) - peak 2, last 5min 2 " ;;
  *"show calls count"*) echo "1 total." ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "fs_cli"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", filepath.Join(dir, "drain.sh"))
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "FS_MAX_DRAIN_SECONDS=30"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("drain: %v %s", err, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("the drain must mark the pod as draining first")
	}
	log, _ := os.ReadFile(filepath.Join(dir, "log"))
	calls := strings.Split(strings.TrimSpace(string(log)), "\n")
	var status, pauseAt int
	for i, c := range calls {
		if strings.HasSuffix(c, "-x status") {
			status++
		}
		if strings.Contains(c, "fsctl pause inbound") {
			pauseAt = i
		}
	}
	if pauseAt != 3 || status != 5 {
		t.Fatalf("want three status checks, the pause, then two more (one call leg, then none); got %q", calls)
	}
	if !strings.Contains(string(out), "no live calls") {
		t.Fatalf("output %q", out)
	}
}

// The drain waits on through a few missed status answers, starting the count again on each good one, and gives up on
// a FreeSWITCH that doesn't answer five times in a row.
func TestDrainRidesOutMissedAnswers(t *testing.T) {
	const ready, miss = "FreeSWITCH (Version 1.10.10) is ready", ""
	legs := func(n string) string { return ready + "|" + n + " session(s) - peak 2, last 5min 2 " }
	for _, tc := range []struct {
		name    string
		answers []string // status answers, one per call; none after the last
		calls   int
		said    string
	}{
		{"misses between answers", []string{ready, miss, miss, miss, miss, legs("1"), miss, miss, miss, miss, legs("0")}, 11, "no live calls"},
		{"never answers", []string{ready}, 6, "not answering"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := strings.ReplaceAll(drainScript, drainMarker, filepath.Join(dir, "draining"))
			script = strings.ReplaceAll(script, "sleep 2", "sleep 0")
			fake := `#!/bin/sh
d='` + dir + `'
case "$*" in
  *"-x status")
    n=$(cat "$d/n" 2>/dev/null || echo 0); echo $((n + 1)) > "$d/n"
    sed -n "$((n + 1))p" "$d/answers" | tr '|' '\n' ;;
esac
`
			files := map[string]string{"drain.sh": script, "fs_cli": fake, "answers": strings.Join(tc.answers, "\n") + "\n"}
			for file, body := range files {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("/bin/sh", filepath.Join(dir, "drain.sh"))
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "FS_MAX_DRAIN_SECONDS=30"}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("drain: %v %s", err, out)
			}
			n, _ := os.ReadFile(filepath.Join(dir, "n"))
			if strings.TrimSpace(string(n)) != strconv.Itoa(tc.calls) || !strings.Contains(string(out), tc.said) {
				t.Fatalf("%s status calls (want %d), output %q (want %q)", strings.TrimSpace(string(n)), tc.calls, out, tc.said)
			}
		})
	}
}

// With spec.recovery (the fail-over file is there), a member a person fails over stops FreeSWITCH at once without
// hanging up its calls, and so does one the operator failed over automatically (freeswitch-fence exits 0: the pod's
// token is refused); any other drain goes on as usual, after a short look for the annotation.
func TestDrainKeepsCallsOfAMemberFailedOver(t *testing.T) {
	for _, tc := range []struct {
		name, failOver string
		fence          string // freeswitch-fence's exit code; empty for none installed
		crash          bool
		said           string
	}{
		{"failed over by hand", "true", "", true, "failed over by hand"},
		{"not failed over", "", "", false, ""},
		{"failed over automatically", "", "0", true, "this pod was failed over"},
		{"pod still there", "", "1", false, ""},
		{"fence can't tell", "", "2", false, ""},
		{"by hand, pod still there", "true", "1", true, "failed over by hand"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := strings.ReplaceAll(drainScript, drainMarker, filepath.Join(dir, "draining"))
			if err := os.WriteFile(filepath.Join(dir, "drain.sh"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			fake := "#!/bin/sh\necho \"$*\" >> '" + dir + "/log'\ncase \"$*\" in\n  *\"-x status\") echo 'FreeSWITCH (Version 1.10.10) is ready'; echo '0 session(s) - peak 2, last 5min 2 ' ;;\nesac\n"
			files := map[string]string{"fs_cli": fake, "fail-over": tc.failOver}
			if tc.fence != "" {
				files["fence"] = "#!/bin/sh\necho \"$*\" > '" + dir + "/fence.args'\nexit " + tc.fence + "\n"
			}
			for file, body := range files {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("/bin/sh", filepath.Join(dir, "drain.sh"))
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "FS_FAIL_OVER_FILE=" + filepath.Join(dir, "fail-over"),
				"FS_DRAIN_LOG=" + filepath.Join(dir, "drain.log"), "FS_FENCE=" + filepath.Join(dir, "fence")}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("drain: %v %s", err, out)
			}
			log, _ := os.ReadFile(filepath.Join(dir, "log"))
			crashed, paused := strings.Contains(string(log), "fsctl crash"), strings.Contains(string(log), "fsctl pause inbound")
			if crashed != tc.crash || paused == tc.crash {
				t.Fatalf("crash %v, pause %v; fs_cli calls %q", crashed, paused, log)
			}
			said, _ := os.ReadFile(filepath.Join(dir, "drain.log"))
			if (tc.said == "") != (len(said) == 0) || !strings.Contains(string(said), tc.said) {
				t.Fatalf("log %q, want %q", said, tc.said)
			}
			if tc.fence != "" {
				args, _ := os.ReadFile(filepath.Join(dir, "fence.args"))
				if want := "check -token " + fenceTokenDir + "/token -ca " + fenceTokenDir + "/ca.crt\n"; string(args) != want {
					t.Fatalf("fence ran with %q, want %q", args, want)
				}
			}
		})
	}
}

func TestLiveScript(t *testing.T) {
	cases := []struct {
		name, status string
		want         int
	}{
		{"ready", fsReady, 0},
		{"up but not ready", "UP 0 years, 0 days, 0 hours, 0 minutes, 3 seconds\nFreeSWITCH (Version 1.10.10) is starting\n", 0},
		{"paused", "UP 0 years, 0 days, 2 hours, 0 minutes, 3 seconds\nFreeSWITCH (Version 1.10.10) is ready (paused)\n", 0},
		{"no answer", "", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := runScript(t, liveScriptName, c.status, "")
			if code != c.want {
				t.Fatalf("exit %d (want %d), output %q", code, c.want, out)
			}
		})
	}
}

// Every fs_cli call reaches the event socket with ESL_PORT and ESL_PASSWORD: the socket refuses the stock password.
func TestScriptsUseTheEventSocketPassword(t *testing.T) {
	args := filepath.Join(t.TempDir(), "args")
	if code, out := runScript(t, liveScriptName, fsReady, "", "ESL_PORT=8022", "ESL_PASSWORD=s3cret", "FAKE_ARGS="+args); code != 0 {
		t.Fatalf("exit %d %q", code, out)
	}
	if got, _ := os.ReadFile(args); !strings.HasPrefix(string(got), "-P 8022 -p s3cret ") {
		t.Fatalf("fs_cli called with %q", got)
	}
	for name, script := range map[string]string{"drain": drainScript, "startup": startupScript, "ready": readyScript, "live": liveScript, "recover": recoverScript} {
		for line := range strings.Lines(script) {
			if strings.Contains(line, "fs_cli -") && !strings.Contains(line, `-P "${ESL_PORT:-8021}" -p "${ESL_PASSWORD:-ClueCon}"`) {
				t.Errorf("%s: fs_cli without the event socket's port and password: %s", name, line)
			}
		}
	}
}

func TestLiveScriptKeepsUnderTheProbeTimeout(t *testing.T) {
	for timeout, want := range map[string]string{"15": "-t 13000", "5": "-t 3000", "3": "-t 2000"} {
		args := filepath.Join(t.TempDir(), "args")
		if code, out := runScript(t, liveScriptName, fsReady, "", "FS_LIVENESS_TIMEOUT_SECONDS="+timeout, "FAKE_ARGS="+args); code != 0 {
			t.Fatalf("timeout %s: exit %d %q", timeout, code, out)
		}
		got, err := os.ReadFile(args)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), want) {
			t.Fatalf("timeout %s: fs_cli called with %q, want %q", timeout, got, want)
		}
	}
}

func TestAddressWaitScript(t *testing.T) {
	f := filepath.Join(t.TempDir(), "external-address")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", addressWaitScript)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "FS_EXTERNAL_ADDRESS_FILE=" + f}
	var out strings.Builder
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case <-done:
		t.Fatalf("returned with an empty file: %q", out.String())
	case <-time.After(1500 * time.Millisecond):
	}
	if err := os.WriteFile(f, []byte("203.0.113.10"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("still waiting after the address appeared")
	}
	if !strings.Contains(out.String(), "waiting for this pod's external address") || !strings.Contains(out.String(), "external address 203.0.113.10") {
		t.Errorf("output %q", out.String())
	}
}

// sofiaConf is what `xml_locate configuration configuration name sofia.conf` prints for a configuration with the
// given profile names.
func sofiaConf(names ...string) string {
	var b strings.Builder
	b.WriteString("<configuration name=\"sofia.conf\" description=\"sofia Endpoint\">\n  <profiles>\n")
	for _, n := range names {
		b.WriteString("    <profile name=\"" + n + "\">\n      <aliases>\n        <alias name=\"x\"/>\n      </aliases>\n" +
			"      <gateways>\n        <gateway name=\"carrier\"/>\n      </gateways>\n    </profile>\n")
	}
	b.WriteString("  </profiles>\n</configuration>\n")
	return b.String()
}

// sofiaStatus is `sofia status` with the given profiles running, each with its plain name as an alias.
func sofiaStatus(names ...string) string {
	var b strings.Builder
	b.WriteString("                     Name\t   Type\t                                      Data\tState\n")
	for _, n := range names {
		b.WriteString("  " + n + "\tprofile\t   sip:mod_sofia@10.0.0.5:5060\tRUNNING (0)\n")
		plain, _, _ := strings.Cut(n, "-")
		b.WriteString("  " + plain + "\talias\t   " + n + "\tALIASED\n")
	}
	return b.String()
}

type recoverRun struct {
	result, log string
	recovered   bool // whether sofia recover ran
	times       string
}

// runRecover runs the recover script with a fake fs_cli. statuses are what `sofia status` prints, one per call,
// the last repeating, so a profile can start while the script waits.
func runRecover(t *testing.T, address, status, conf string, statuses ...string) recoverRun {
	t.Helper()
	dir, bin := t.TempDir(), t.TempDir()
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, recoverScriptName), recoverScript, 0o755)
	write(filepath.Join(bin, "status.out"), status, 0o644)
	write(filepath.Join(bin, "conf.out"), conf, 0o644)
	for i, s := range statuses {
		write(filepath.Join(bin, "sofia."+strconv.Itoa(i)), s, 0o644)
	}
	addrFile := filepath.Join(dir, "external-address")
	if address != "" {
		write(addrFile, address+"\n", 0o644)
	}
	fake := `#!/bin/sh
for a; do last=$a; done
b='` + bin + `'
case "$last" in
  status) cat "$b/status.out" ;;
  'xml_locate configuration configuration name sofia.conf') cat "$b/conf.out" ;;
  'sofia status')
    n=$(cat "$b/n" 2>/dev/null || echo 0)
    [ -e "$b/sofia.$n" ] && echo $((n + 1)) > "$b/n" || n=$((n - 1))
    cat "$b/sofia.$n" ;;
  'sofia recover') touch "$b/recovered"; echo "Recovered 4 call(s)" ;;
esac
`
	write(filepath.Join(bin, "fs_cli"), fake, 0o755)
	result, logFile := filepath.Join(dir, "recovered"), filepath.Join(dir, "log")
	cmd := exec.Command("/bin/sh", filepath.Join(dir, recoverScriptName))
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FS_RECOVERY_WAIT_SECONDS=3",
		"FS_EXTERNAL_ADDRESS_FILE=" + addrFile, "FS_RECOVERED_FILE=" + result, "FS_RECOVERY_LOG=" + logFile}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("recover.sh must always succeed (a failed postStart hook kills the container): %v: %s", err, out)
	}
	r := recoverRun{}
	b, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	r.result, r.times, _ = strings.Cut(strings.TrimSpace(string(b)), "\n")
	if b, err := os.ReadFile(logFile); err == nil {
		r.log = string(b)
	}
	_, err = os.Stat(filepath.Join(bin, "recovered"))
	r.recovered = err == nil
	return r
}

var recoverTimes = regexp.MustCompile(`^started=\S+ profiles=(\S*) done=\S+$`)

func TestRecoverScript(t *testing.T) {
	const addr = "203.0.113.10"
	named := []string{"backend-203-0-113-10", "trunks-203-0-113-10"}
	for _, tc := range []struct {
		name, address, status, conf string
		statuses                    []string
		recovers                    bool
		want                        string
	}{
		{"every profile running and named", addr, fsReady, sofiaConf(named...),
			[]string{sofiaStatus(named...)}, true, "Recovered 4 call(s)"},
		{"waits for the last profile to start", addr, fsReady, sofiaConf(named...),
			[]string{sofiaStatus(named[1]), sofiaStatus(named[1]), sofiaStatus(named...)}, true, "Recovered 4 call(s)"},
		{"a profile that never starts", addr, fsReady, sofiaConf(named...),
			[]string{sofiaStatus(named[1])}, false, "skipped: SIP profiles not all running after 3s (missing backend-203-0-113-10); calls not recovered"},
		{"FreeSWITCH never ready", addr, "", sofiaConf(named...),
			[]string{sofiaStatus(named...)}, false, "(FreeSWITCH not ready)"},
		{"a profile under a shared name", addr, fsReady, sofiaConf("backend", named[1]),
			[]string{sofiaStatus("backend", named[1])}, false, "skipped: SIP profile backend is not named for this pod's address"},
		{"another address's name", addr, fsReady, sofiaConf("trunks-203-0-113-11"),
			[]string{sofiaStatus("trunks-203-0-113-11")}, false, "is not named for this pod's address (NAME-203-0-113-10)"},
		{"no address", "", fsReady, sofiaConf(named...),
			[]string{sofiaStatus(named...)}, false, "skipped: this pod has no external address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runRecover(t, tc.address, tc.status, tc.conf, tc.statuses...)
			if r.recovered != tc.recovers {
				t.Errorf("sofia recover ran: %v, want %v (result %q)", r.recovered, tc.recovers, r.result)
			}
			if !strings.Contains(r.result, tc.want) {
				t.Errorf("result %q, want it to hold %q", r.result, tc.want)
			}
			if want := "freeswitch-operator: recovery: " + r.result + "\n"; r.log != want {
				t.Errorf("log %q, want %q", r.log, want)
			}
			// Each time is in milliseconds (date's %3N, which macOS's date lacks); the profiles' is set once they all ran.
			if m := recoverTimes.FindStringSubmatch(r.times); m == nil || (tc.recovers && m[1] == "") {
				t.Errorf("times %q: want started=, profiles= (set when sofia recover ran) and done=", r.times)
			}
		})
	}
}

// The recovery waits as long for FreeSWITCH as the startup probe does.
func TestRecoveryWaitsAsLongAsTheStartupProbe(t *testing.T) {
	if want := strconv.Itoa(int(startupGraceSeconds)); recoveryWaitSeconds != want {
		t.Errorf("recoveryWaitSeconds is %s, startupGraceSeconds %s", recoveryWaitSeconds, want)
	}
}
