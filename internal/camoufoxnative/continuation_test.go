package camoufoxnative

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestChromeStreamBridgeContinuationResponseBehavior(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}

	round1WithTiming := `[[[[[[[[null,"cat story"]],"model"]]],null,[231,null,255,null,[[1,231]],null,null,null,null,24],null,null,null,null,"v1_ChdZNmNqYTZ5QUlzdVI2ZGtQX1BQNS1BdxIWWTZjamFfX1lLTHlMcXRzUGdQWExlQQ"],[[[[[[null,""]],"model"],2,null,null,null,null,null,null,"cursor-token-round1"]],null,[231,null,255,null,[[1,231]],null,null,null,null,24],null,null,null,null,"v1_ChdZNmNqYTZ5QUlzdVI2ZGtQX1BQNS1BdxIWWTZjamFfX1lLTHlMcXRzUGdQWExlQQ"],[null,null,null,["1797498723666751",90867132,252902016]]]]`
	round1NoTiming := `[[[[[[[[null,"long output"]],"model"]]],null,[68285,62681,133821,null,[[1,68285]],null,[[1,62681]],null,null,2855],null,null,null,null,"v1_ChdUMzhqYTVxVUpQZjBxdHNQNWR1ZTZBWRIXVDM4amFfTHhNZW1McXRzUDRfbXFtQUU"],[[[[[[null,""]],"model"],2,null,null,null,null,null,null,"cursor-token-notiming"]],null,[68285,62681,133821,null,[[1,68285]],null,[[1,62681]],null,null,2855],null,null,null,null,"v1_ChdUMzhqYTVxVUpQZjBxdHNQNWR1ZTZBWRIXVDM4amFfTHhNZW1McXRzUDRfbXFtQUU"]]]`
	pageContinuationBody := `["models/gemini-4-hydrogen",[[[[null,"hi"]],"user"]],null,[null,null,null,65536],"!page-proof",null,null,null,null,null,null,null,null,null,null,null,"cursor-token-round1"]`
	directContinuationBody := `["models/gemini-4-hydrogen",[[[[null,"hi"]],"user"]],null,[null,null,null,65536],"!direct-proof",null,null,null,null,null,null,null,null,null,null,null,"cursor-token-round1"]`

	harness := `
const fs = require("node:fs");
const crypto = require("node:crypto");
const input = JSON.parse(fs.readFileSync(0, "utf8"));
const bridgeSrc = input.bridgeSrc;
const round1WithTiming = input.round1WithTiming;
const round1NoTiming = input.round1NoTiming;
const pageContBody = input.pageContBody;
const directContBody = input.directContBody;
const directMark = input.directMark;
const pageContentType = "application/json+protobuf";
const genPath = input.genPath;

const observers = new Map();
const emitted = [];
globalThis.window = {
  addEventListener() {},
};
globalThis.ChromeUtils = {
  generateQI() { return function() { return this; }; },
  importESModule(uri) {
    if (uri.includes("NetUtil")) {
      return {
        NetUtil: {
          readInputStream(s, count) {
            const slice = s._buf.subarray(s._pos, s._pos + count);
            s._pos += slice.length;
            return Uint8Array.from(slice).buffer;
          },
        },
      };
    }
    if (uri.includes("NavigableManager")) return { NavigableManager: { getIdForBrowsingContext(bc) { return bc ? bc.id : ""; } } };
    return {};
  },
};
globalThis.BrowsingContext = {
  get(id) { return { id, top: { id } }; },
};
globalThis.Services = {
  tm: { mainThread: {} },
  obs: {
    addObserver(obs, topic) {
      if (!observers.has(topic)) observers.set(topic, new Set());
      observers.get(topic).add(obs);
    },
    removeObserver(obs, topic) {
      observers.get(topic)?.delete(obs);
    },
  },
};
globalThis.Components = {
  isSuccessCode(code) { return code === 0; },
};
globalThis.Cr = { NS_OK: 0, NS_BINDING_ABORTED: 0x804b0002 };
globalThis.Ci = {
  nsIHttpChannel: "nsIHttpChannel",
  nsIHttpChannelInternal: "nsIHttpChannelInternal",
  nsIIdentifiableChannel: "nsIIdentifiableChannel",
  nsIUploadChannel: "nsIUploadChannel",
  nsIUploadChannel2: "nsIUploadChannel2",
  nsISeekableStream: { NS_SEEK_SET: 0 },
  nsIBinaryInputStream: "nsIBinaryInputStream",
  nsIStringInputStream: "nsIStringInputStream",
  nsITraceableChannel: "nsITraceableChannel",
  nsIPipe: "nsIPipe",
  nsIStreamListenerTee: "nsIStreamListenerTee",
  nsIReplacedHttpResponse: "nsIReplacedHttpResponse",
  nsICryptoHash: "nsICryptoHash",
};
globalThis.Cc = {
  "@mozilla.org/pipe;1": {
    createInstance() {
      const pipe = {
        _chunks: [],
        _closed: false,
        _waiter: null,
        init() {},
        outputStream: {
          write(buf) {
            pipe._chunks.push(Buffer.from(buf));
            const w = pipe._waiter;
            if (w) { pipe._waiter = null; w.onInputStreamReady(pipe.inputStream); }
          },
          close() {
            pipe._closed = true;
            const w = pipe._waiter;
            if (w) { pipe._waiter = null; w.onInputStreamReady(pipe.inputStream); }
          },
        },
        inputStream: {
          _buf: Buffer.alloc(0),
          _pos: 0,
          _compact() {
            if (pipe._chunks.length) {
              this._buf = Buffer.concat([this._buf.subarray(this._pos), ...pipe._chunks]);
              this._pos = 0;
              pipe._chunks = [];
            }
          },
          available() {
            this._compact();
            const rem = this._buf.length - this._pos;
            if (rem > 0) return rem;
            if (pipe._closed) throw new Error("CLOSED");
            return 0;
          },
          asyncWait(cb) { pipe._waiter = cb; },
          close() { pipe._closed = true; },
        },
      };
      return pipe;
    },
  },
  "@mozilla.org/network/stream-listener-tee;1": {
    createInstance() {
      let orig = null, out = null, obs = null;
      return {
        init(o, s, r) { orig = o; out = s; obs = r; },
        onStartRequest(req) { orig?.onStartRequest?.(req); obs?.onStartRequest?.(req); },
        onDataAvailable(req, input, off, count) {
          const slice = input._buf.subarray(input._pos, input._pos + count);
          input._pos += slice.length;
          out.write(slice);
          orig?.onDataAvailable?.(req, { _buf: slice, _pos: 0 }, off, slice.length);
        },
        onStopRequest(req, status) { orig?.onStopRequest?.(req, status); obs?.onStopRequest?.(req, status); },
      };
    },
  },
  "@mozilla.org/binaryinputstream;1": {
    createInstance() {
      let buf = Buffer.alloc(0);
      let off = 0;
      return {
        setInputStream(s) { buf = s._buf; off = s._pos || 0; },
        available() { return Math.max(0, buf.length - off); },
        readBytes(n) { const slice = buf.subarray(off, off + n); off += slice.length; return slice.toString("latin1"); },
        readByteArray(n) { const slice = buf.subarray(off, off + n); off += slice.length; return Uint8Array.from(slice); },
      };
    },
  },
  "@mozilla.org/io/string-input-stream;1": {
    createInstance() {
      return {
        _buf: Buffer.alloc(0),
        _pos: 0,
        setByteStringData(str) { this._buf = Buffer.from(str, "latin1"); this._pos = 0; },
      };
    },
  },
  "@mozilla.org/network/replaced-http-response;1": {
    createInstance() {
      return {
        responseStatus: 0,
        responseStatusText: "",
        responseBody: "",
        headers: {},
        setResponseHeader(k, v) { this.headers[k] = v; },
      };
    },
  },
  "@mozilla.org/security/hash;1": {
    createInstance() {
      const h = crypto.createHash("sha256");
      return {
        SHA256: 4,
        init() {},
        update(arr) { h.update(Buffer.from(arr)); },
        finish(asBase64) {
          const d = h.digest();
          return asBase64 ? d.toString("base64") : d.toString("latin1");
        },
      };
    },
  },
};

function notify(topic, ch) {
  for (const obs of observers.get(topic) || []) obs.observe(ch, topic, null);
}

let nextChannelId = 100;
let uploadReads = 0;
function makeChannel(ctxId, bodyStr, contentType) {
  const buf = Buffer.from(bodyStr, "utf8");
  const requestHeaders = new Map([["content-type", contentType || pageContentType]]);
  const stream = {
    _buf: buf,
    _pos: 0,
    QueryInterface() { return this; },
    available() { return Math.max(0, this._buf.length - this._pos); },
    tell() { return this._pos; },
    seek(_whence, pos) { this._pos = pos; },
  };
  let listener = { onStartRequest() {}, onDataAvailable() {}, onStopRequest() {} };
  return {
    channelId: nextChannelId++,
    requestMethod: "POST",
    URI: { filePath: genPath, asciiHost: "alkalimakersuite-pa.clients6.google.com", spec: "https://alkalimakersuite-pa.clients6.google.com" + genPath },
    loadInfo: { browsingContextID: ctxId, topBrowsingContextID: ctxId, originAttributes: { userContextId: 0 } },
    get uploadStream() { uploadReads++; return stream; },
    responseStatus: 200,
    status: 0,
    canceledCode: 0,
    suspended: false,
    overridden: null,
    replacedBody: null,
    QueryInterface() { return this; },
    cancel(code) { this.canceledCode = code; },
    suspend() { this.suspended = true; },
    resume() { this.suspended = false; },
    requestHeaders,
    getRequestHeader(name) {
      const value = requestHeaders.get(name.toLowerCase());
      if (value === undefined) throw new Error("NS_ERROR_NOT_AVAILABLE");
      return value;
    },
    setRequestHeader(name, value) { requestHeaders.set(name.toLowerCase(), value); },
    explicitSetUploadStream(s) { this.replacedBody = s._buf.toString("utf8"); this.uploadStream = s; },
    setResponseOverride(rep) { this.overridden = rep; },
    visitResponseHeaders(v) { v.visitHeader("Content-Type", "application/json+protobuf; charset=UTF-8"); },
    setNewListener(next) { const prev = listener; listener = next; return prev; },
    deliverResponse(respText) {
      notify("http-on-examine-response", this);
      const rbuf = Buffer.from(respText, "utf8");
      listener.onStartRequest(this);
      listener.onDataAvailable(this, { _buf: rbuf, _pos: 0 }, 0, rbuf.length);
      listener.onStopRequest(this, 0);
    },
  };
}

const install = eval("(" + bridgeSrc + ")");
install(msg => emitted.push(msg), 0);
const bridge = window.__aistudioBridge;

// 1. Armed round 1 with timing trailer
bridge.armContext("tab-1", "stream-1", "", 0);
bridge.deliverBody("stream-1", Buffer.from(pageContBody).toString("base64"));
const chRound1 = makeChannel("tab-1", '["models/gemini-4-hydrogen",[[[[null,"hi"]],"user"]]]');
notify("http-on-modify-request", chRound1);
chRound1.deliverResponse(round1WithTiming);
bridge.unarm("tab-1", "stream-1");

// 2. Page automatic continuation after round 1 (must be overridden locally, not sent upstream)
const chPageCont = makeChannel("tab-1", pageContBody);
notify("http-on-modify-request", chPageCont);

// 3. SendProtected continuation carrying the direct mark passes through; a concurrent page continuation is still answered locally
const readsBeforeDirect = uploadReads;
const chDirectCont = makeChannel("tab-1", directContBody, pageContentType + directMark);
notify("http-on-modify-request", chDirectCont);
const chPageContDuringDirect = makeChannel("tab-1", pageContBody);
notify("http-on-modify-request", chPageContDuringDirect);
const generateUploadReads = uploadReads - readsBeforeDirect;

// 4. Any other unarmed page GenerateContent without the mark is answered locally
const chUnarmedNonCont = makeChannel("tab-1", '["models/gemini-4-hydrogen",[[[[null,"raw"]],"user"]]]');
notify("http-on-modify-request", chUnarmedNonCont);

// 6. Round 1 without timing trailer on tab-2 -> continuation response omits timing trailer
bridge.armContext("tab-2", "stream-3", "", 0);
bridge.deliverBody("stream-3", Buffer.from(pageContBody).toString("base64"));
const chRound1NoTiming = makeChannel("tab-2", '["models/gemini-4-neon",[[[[null,"hi"]],"user"]]]');
notify("http-on-modify-request", chRound1NoTiming);
chRound1NoTiming.deliverResponse(round1NoTiming);
bridge.unarm("tab-2", "stream-3");
const chPageContNoTiming = makeChannel("tab-2", pageContBody);
notify("http-on-modify-request", chPageContNoTiming);

console.log(JSON.stringify({
  pageCont: { canceled: chPageCont.canceledCode, overridden: chPageCont.overridden },
  directCont: { canceled: chDirectCont.canceledCode, overridden: chDirectCont.overridden, contentType: chDirectCont.requestHeaders.get("content-type") },
  pageContDuringDirect: { canceled: chPageContDuringDirect.canceledCode, overridden: chPageContDuringDirect.overridden },
  unarmedNonCont: { canceled: chUnarmedNonCont.canceledCode, overridden: chUnarmedNonCont.overridden },
  generateUploadReads,
  pageContNoTiming: { canceled: chPageContNoTiming.canceledCode, overridden: chPageContNoTiming.overridden },
}));
`

	scriptPath := filepath.Join(t.TempDir(), "harness.cjs")
	if err := os.WriteFile(scriptPath, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{
		"bridgeSrc":        chromeStreamBridgeFunction,
		"round1WithTiming": round1WithTiming,
		"round1NoTiming":   round1NoTiming,
		"pageContBody":     pageContinuationBody,
		"directContBody":   directContinuationBody,
		"directMark":       directGenerateMark,
		"genPath":          generateContentPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodePath, scriptPath)
	cmd.Stdin = strings.NewReader(string(payload))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bridge harness failed: %v\n%s", err, string(out))
	}

	type overrideRes struct {
		ResponseStatus     int               `json:"responseStatus"`
		ResponseStatusText string            `json:"responseStatusText"`
		ResponseBody       string            `json:"responseBody"`
		Headers            map[string]string `json:"headers"`
	}
	type caseRes struct {
		Canceled    int          `json:"canceled"`
		Overridden  *overrideRes `json:"overridden"`
		ContentType string       `json:"contentType"`
	}
	var got struct {
		PageCont             caseRes `json:"pageCont"`
		DirectCont           caseRes `json:"directCont"`
		PageContDuringDirect caseRes `json:"pageContDuringDirect"`
		UnarmedNonCont       caseRes `json:"unarmedNonCont"`
		GenerateUploadReads  int     `json:"generateUploadReads"`
		PageContNoTiming     caseRes `json:"pageContNoTiming"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("parse harness output: %v\n%s", err, string(out))
	}

	checkSyntheticEnd := func(label string, res caseRes, wantPromptTokens float64, wantTiming bool) {
		t.Helper()
		if res.Canceled != 0 {
			t.Fatalf("%s: unexpected cancel code %d", label, res.Canceled)
		}
		if res.Overridden == nil {
			t.Fatalf("%s: expected setResponseOverride so request never reaches upstream", label)
		}
		if res.Overridden.ResponseStatus != 200 {
			t.Fatalf("%s: status = %d, want 200", label, res.Overridden.ResponseStatus)
		}
		if gotCT := res.Overridden.Headers["Content-Type"]; gotCT != "application/json+protobuf; charset=UTF-8" {
			t.Fatalf("%s: Content-Type = %q", label, gotCT)
		}
		var outer [][]any
		if err := json.Unmarshal([]byte(res.Overridden.ResponseBody), &outer); err != nil {
			t.Fatalf("%s: invalid JSON body %q: %v", label, res.Overridden.ResponseBody, err)
		}
		if len(outer) != 1 {
			t.Fatalf("%s: outer len = %d, want 1", label, len(outer))
		}
		chunks := outer[0]
		wantChunks := 1
		if wantTiming {
			wantChunks = 2
		}
		if len(chunks) != wantChunks {
			t.Fatalf("%s: chunks len = %d, want %d; body=%s", label, len(chunks), wantChunks, res.Overridden.ResponseBody)
		}
		endChunk, ok := chunks[0].([]any)
		if !ok || len(endChunk) < 8 {
			t.Fatalf("%s: end chunk len = %d, want >= 8; body=%s", label, len(endChunk), res.Overridden.ResponseBody)
		}
		cands, _ := endChunk[0].([]any)
		cand0, _ := cands[0].([]any)
		if len(cand0) < 2 || cand0[1] != float64(1) {
			t.Fatalf("%s: finishReason = %#v, want 1", label, cand0)
		}
		usage, ok := endChunk[2].([]any)
		if !ok || len(usage) < 5 || usage[0] != wantPromptTokens || usage[2] != wantPromptTokens {
			t.Fatalf("%s: usage = %#v, want prompt/total=%v", label, endChunk[2], wantPromptTokens)
		}
		respID, _ := endChunk[7].(string)
		if !strings.HasPrefix(respID, "v1_") {
			t.Fatalf("%s: responseId = %q, want v1_*", label, respID)
		}
		rawID, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(respID, "v1_"))
		if err != nil || len(rawID) != 50 || rawID[0] != 0x0a || rawID[1] != 23 || rawID[25] != 0x12 || rawID[26] != 23 {
			t.Fatalf("%s: responseId protobuf mismatch: %q err=%v len=%d", label, respID, err, len(rawID))
		}
		if wantTiming {
			timingChunk, ok := chunks[1].([]any)
			if !ok || len(timingChunk) != 4 {
				t.Fatalf("%s: timing chunk = %#v", label, chunks[1])
			}
			inner, ok := timingChunk[3].([]any)
			if !ok || len(inner) != 3 || inner[1] != float64(90867132) || inner[2] != float64(252902016) {
				t.Fatalf("%s: timing inner = %#v", label, timingChunk[3])
			}
			if s, _ := inner[0].(string); len(s) < 16 {
				t.Fatalf("%s: timing epoch_us = %q", label, s)
			}
		}
	}

	checkSyntheticEnd("pageCont", got.PageCont, 255, true)
	checkSyntheticEnd("pageContDuringDirect", got.PageContDuringDirect, 255, true)
	checkSyntheticEnd("unarmedNonCont", got.UnarmedNonCont, 255, true)
	checkSyntheticEnd("pageContNoTiming", got.PageContNoTiming, 133821, false)

	if got.DirectCont.Canceled != 0 || got.DirectCont.Overridden != nil {
		t.Fatalf("directCont should pass through to upstream: %+v", got.DirectCont)
	}
	if got.DirectCont.ContentType != "application/json+protobuf" {
		t.Fatalf("directCont Content-Type sent upstream = %q, want the page value without the direct mark", got.DirectCont.ContentType)
	}
	if got.GenerateUploadReads != 0 {
		t.Fatalf("bridge read the GenerateContent upload body %d times; direct and page requests must be told apart without reading it", got.GenerateUploadReads)
	}
}
