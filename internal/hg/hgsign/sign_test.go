package hgsign

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
)

func readVectors(t *testing.T, name string) [][]string {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows [][]string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		if line := sc.Text(); line != "" && !strings.HasPrefix(line, "#") {
			rows = append(rows, strings.Split(line, "\t"))
		}
	}
	if len(rows) < 8 {
		t.Fatalf("only %d vectors in %s", len(rows), name)
	}
	return rows
}

func vectorBody(t *testing.T, col string) []byte {
	if col == "-" {
		return nil
	}
	body, err := hex.DecodeString(col)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// The vectors are headers the real SDK produced; both carry their random in
// the clear (gorgon bytes 2-3, helios bytes 0-3).
func TestGorgonHeliosMatchSDK(t *testing.T) {
	for _, cols := range readVectors(t, "headers_v5.tsv") {
		rawURL, body, gorgon, helios := cols[0], vectorBody(t, cols[1]), cols[3], cols[4]
		ts64, _ := strconv.ParseUint(cols[2], 10, 32)
		ts := uint32(ts64)
		query := rawURL[strings.IndexByte(rawURL, '?')+1:]
		g, _ := hex.DecodeString(gorgon)
		if got := xGorgon(query, body, body != nil, ts, uint32(g[2])|uint32(g[3])<<8); got != gorgon {
			t.Errorf("x-gorgon = %s, want %s", got, gorgon)
		}
		h, _ := base64.StdEncoding.DecodeString(helios)
		if got := heliosV5(ts, binary.LittleEndian.Uint32(h[:4])); got != helios {
			t.Errorf("x-helios = %s, want %s", got, helios)
		}
	}
}

func TestMedusaMatchesSDK(t *testing.T) {
	for i, cols := range readVectors(t, "medusa_v5.tsv") {
		rawURL, body, deviceID, want := cols[0], vectorBody(t, cols[1]), cols[3], cols[6]
		ts, _ := strconv.ParseUint(cols[2], 10, 32)
		var env MedusaEnv
		var rnd MedusaRandom
		if err := json.Unmarshal([]byte(cols[4]), &env); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(cols[5]), &rnd); err != nil {
			t.Fatal(err)
		}
		env.Status = medusaEmulatorStatus
		in, ok := newMedusaV5Input(rawURL[strings.IndexByte(rawURL, '?')+1:], body, uint32(ts))
		if !ok {
			t.Fatalf("vector %d selects an unsupported field-13 variant", i)
		}
		if got := assembleMedusaV5(in, deviceID, env, rnd); got != want {
			t.Errorf("vector %d: x-medusa differs", i)
		}
	}
}

var fixedEntropy = Entropy{NowSecs: 1_700_000_000, GorgonRandom: 0x1234, HeliosRandom: 1, MessageRandom: 1, Random: 1, PackedRandom: 1, EnvLaunch: 100, EnvPID: 10001}

func TestSignGETDeterministicWithFixedEntropy(t *testing.T) {
	pairs := [][2]string{{"iid", "2"}, {"device_id", "1"}, {"aid", "8662"}, {"book_type", "2"}}
	ent := fixedEntropy
	q1, h1 := SignGET(pairs, 1_700_000_000_123, "1", "7.3.9.32", &ent)
	q2, h2 := SignGET(pairs, 1_700_000_000_123, "1", "7.3.9.32", &ent)
	if !strings.HasPrefix(q1, "iid=2&device_id=1&aid=8662&book_type=2&ts=") || !strings.Contains(q1, "&_rticket=") {
		t.Fatalf("query = %s", q1)
	}
	for _, k := range []string{"x-gorgon", "x-helios", "x-khronos", "x-ss-req-ticket"} {
		if h1[k] == "" || h1[k] != h2[k] {
			t.Fatalf("%s not deterministic: %q vs %q", k, h1[k], h2[k])
		}
	}
	if q1 != q2 {
		t.Fatalf("query not deterministic")
	}
	if h1["x-ss-stub"] != "" || h1["Content-Type"] != "" {
		t.Fatal("GET carries body headers")
	}
}

func TestSignPOSTStubCoversGzippedWireBody(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(`{"update_datas":[{"book_id":1}]}`))
	_ = zw.Close()
	wire := buf.Bytes()
	ent := fixedEntropy
	_, headers := SignPOST("/reading/bookapi/read_history/update/v", [][2]string{{"aid", "8662"}}, 1_700_000_000_123, "1", "7.3.9.32", wire, &ent)
	sum := md5.Sum(wire)
	if want := strings.ToUpper(hex.EncodeToString(sum[:])); headers["x-ss-stub"] != want {
		t.Fatalf("x-ss-stub = %s, want %s", headers["x-ss-stub"], want)
	}
	_, get := SignGET([][2]string{{"aid", "8662"}}, 1_700_000_000_123, "1", "7.3.9.32", &ent)
	if get["x-gorgon"] == headers["x-gorgon"] {
		t.Fatal("POST signature does not cover the body")
	}
}

func TestSignDeviceClearsPlaybackRiskFlags(t *testing.T) {
	pairs := [][2]string{
		{"device_type", "23127PN0CC"},
		{"device_brand", "Xiaomi"},
		{"os_version", "14"},
		{"version_name", "7.3.9.32"},
		{"device_id", "1234567890123456"},
	}
	ent := fixedEntropy
	_, getH := SignGET(pairs, 1_700_000_000_123, "1234567890123456", "7.3.9.32", &ent)
	_, postH := SignPOST("/novel/player/multi_video_model/player/v1", pairs, 1_700_000_000_123, "1234567890123456", "7.3.9.32", []byte(`{}`), &ent)
	for name, h := range map[string]map[string]string{"GET": getH, "POST": postH} {
		g, err := hex.DecodeString(h["x-gorgon"])
		if err != nil || len(g) < 6 {
			t.Fatalf("%s x-gorgon invalid: %q (%v)", name, h["x-gorgon"], err)
		}
		if g[4] != 0 || g[5] != 0 {
			t.Fatalf("%s x-gorgon flag bytes = %02x%02x, want 0000 (bit 6 / bit 8 rejected by playback)", name, g[4], g[5])
		}
	}
}
