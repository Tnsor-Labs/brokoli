#!/usr/bin/env node
// Reference brokoli.task-runtime/v1 harness for the `node` runtime class
// (ADR-033 sections 3 and 7) -- the second required reference adapter
// alongside pkg/taskharness/pyharness, and the proof that this protocol
// is genuinely language-neutral rather than "whatever Python happens to
// do."
//
// Mirrors harness.py's behavior frame for frame: read exactly one
// 'start' frame from stdin, emit 'ready', load the invocation descriptor
// it points to (this adapter's own convention -- see invocation.go's
// Invocation type), import the named module, call the named symbol, and
// write a task-result-v1 candidate manifest to result_path before
// emitting 'completed'.
//
// Two deliberate differences from harness.py, both forced by the
// language rather than chosen:
//
//   - Kwargs are passed as ONE object argument (`fn(kwargs)`), since
//     JavaScript has no keyword arguments. Python's `func(**kwargs)` has
//     no faithful JS equivalent; an options object is the idiomatic one.
//   - The result is awaited, so an `async` task function works. Python's
//     reference harness calls synchronously.
//
// Failure taxonomy (ADR-033 section 14), identical to harness.py: a
// throw from the task itself is 'user_code'; anything wrong with what
// the worker handed this harness is 'contract_violation'. Categories
// only a trusted worker may originate (runtime_protocol, platform,
// resource_exhausted, lease_lost) are never emitted here.
//
// Known limitation, identical to harness.py and named rather than
// hidden: this harness does not read a mid-task 'cancel' frame. The
// worker's SIGTERM/SIGKILL escalation after the cancellation grace
// period (pkg/taskharness.Run) covers it fully; only the cooperative
// shutdown path is unimplemented.
//
// Resource ceilings: unlike harness.py, which self-applies RLIMIT_AS,
// the memory ceiling is applied by the parent as V8's
// --max-old-space-size flag (see invocation.go's Command, mirroring
// pkg/codeexec/worker.go's own TypeScript convention). CPU, file size
// and open files are enforced externally via pkg/proctree before this
// process starts, exactly as they are for Python.

import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import process from "node:process";
import readline from "node:readline";
import { pathToFileURL } from "node:url";

const PROTOCOL = "brokoli.task-runtime/v1";
const ADAPTER = "brokoli-node-taskharness";
const ADAPTER_VERSION = "0.1.0";

// stdout is for the frames. What the task prints with console.log or writes to
// process.stdout goes to stderr. Node has no way to do the same for a child
// process that inherits stdout.
const writeFrame = process.stdout.write.bind(process.stdout);
process.stdout.write = process.stderr.write.bind(process.stderr);

function emit(frame) {
  writeFrame(JSON.stringify(frame) + "\n");
}

function fail(category, code, message, retryable = false) {
  emit({ type: "failed", failure: { category, code, message, retryable } });
}

async function readStartFrame() {
  const rl = readline.createInterface({ input: process.stdin });
  let line = null;
  for await (const l of rl) {
    line = l;
    break;
  }
  rl.close();
  if (line === null) {
    // No frame to report a failure into (ready was never sent) -- the
    // worker's own "exited before any terminal frame" detection is where
    // this belongs, not something this harness narrates.
    process.exit(1);
  }
  let start;
  try {
    start = JSON.parse(line);
  } catch (err) {
    fail("contract_violation", "malformed_start", `start frame is not valid JSON: ${err.message}`);
    process.exit(1);
  }
  if (start.type !== "start" || start.protocol !== PROTOCOL) {
    fail("contract_violation", "unexpected_start", "first frame was not a valid start frame");
    process.exit(1);
  }
  return start;
}

function loadInvocation(invocationPath) {
  const inv = JSON.parse(fs.readFileSync(invocationPath, "utf8"));
  for (const key of ["module", "symbol", "interface_digest"]) {
    if (!(key in inv)) {
      throw new Error(`invocation descriptor is missing required key '${key}'`);
    }
  }
  return inv;
}

// resolveModuleFile mirrors Python's "module name resolved against a
// search path" convention, which Node has no direct equivalent for: it
// tries each root for the candidate filenames a bundled task module can
// plausibly use, in a fixed order, and names every path it tried when
// none exists (rather than surfacing Node's own resolver error, which
// would name only the last attempt).
function resolveModuleFile(roots, moduleName) {
  const tried = [];
  for (const root of roots) {
    for (const candidate of [
      `${moduleName}.mjs`,
      `${moduleName}.js`,
      path.join(moduleName, "index.mjs"),
      path.join(moduleName, "index.js"),
    ]) {
      const full = path.join(root, candidate);
      tried.push(full);
      if (fs.existsSync(full)) return full;
    }
  }
  throw new Error(`cannot resolve module '${moduleName}'; tried: ${tried.join(", ")}`);
}

const DATASET_FILENAME = "result.ndjson";

// readInputRows reads the NDJSON rows the trusted worker staged for this
// attempt. Written by the worker, not the task, so this is a cooperating
// file rather than untrusted input -- a malformed line here is a bug in
// the worker, reported as contract_violation because the harness cannot
// tell the task anything useful about it.
function readInputRows(inputPath) {
  const rows = [];
  let lineNo = 0;
  for (const line of fs.readFileSync(inputPath, "utf8").split("\n")) {
    lineNo++;
    const trimmed = line.trim();
    if (!trimmed) continue;
    try {
      const row = parsePreservingBigInts(trimmed);
      if (trimmed.includes('"$bptd"')) readBytes(row);
      rows.push(row);
    } catch (err) {
      throw new Error(`input row ${lineNo} is not valid JSON: ${err.message}`);
    }
  }
  return rows;
}

// readBytes puts a Uint8Array in place of each cell that holds bytes in the form
// of a task's values, {"$bptd":"bytes","value":"<base64>"} (ADR-032 section 4).
function readBytes(row) {
  for (const [column, value] of Object.entries(row)) {
    if (value?.$bptd === "bytes" && typeof value.value === "string" && Object.keys(value).length === 2) {
      row[column] = Uint8Array.from(Buffer.from(value.value, "base64"));
    }
  }
}

// BIGINT_SENTINEL prefixes a string standing in for an integer literal
// JavaScript's number type cannot hold. The leading space makes an
// accidental collision with real task data essentially impossible while
// staying valid JSON.
const BIGINT_SENTINEL = " \u0000brokoli:bigint:";

// parsePreservingBigInts decodes one JSON document, yielding a BigInt
// for any integer literal outside the exactly-representable range.
//
// brokoli#479 lost 64-bit integers in Go; #492 found the same class live
// here. JavaScript has no wider number, so the fix is BigInt -- but
// JSON.parse has already destroyed the value by the time any reviver
// sees it, and the ES2025 reviver source access that would solve it
// cleanly works on Node 24 and SILENTLY does nothing on Node 20, which
// is still supported.
//
// So the numbers are handled before the parse and everything else is
// left to JSON.parse: out-of-range integer literals are rewritten as
// sentinel strings, then revived as BigInt. Escapes, unicode, nesting
// and duplicate keys stay JSON.parse's problem, which is the point --
// a hand-written JSON parser to fix numbers would be a much larger
// surface to get wrong.
//
// Note the check that looks obvious does not work: `v === 9007199254740993`
// is TRUE after the value has been altered, because the literal in the
// comparison rounds identically. Only the raw text knows.
function parsePreservingBigInts(text) {
  return JSON.parse(quoteUnsafeIntegers(text), (_k, v) =>
    typeof v === "string" && v.startsWith(BIGINT_SENTINEL)
      ? BigInt(v.slice(BIGINT_SENTINEL.length))
      : v,
  );
}

// quoteUnsafeIntegers rewrites every out-of-range integer literal as a
// sentinel string, leaving everything else byte-identical.
//
// Strings are skipped so digits inside them are never touched, escapes
// included. A literal carrying a fraction or exponent is left alone: it
// never claimed to be an exact integer.
function quoteUnsafeIntegers(raw) {
  let out = "";
  let i = 0;
  while (i < raw.length) {
    const c = raw[i];
    if (c === '"') {
      const start = i;
      i++;
      while (i < raw.length) {
        if (raw[i] === "\\") { i += 2; continue; }
        if (raw[i] === '"') { i++; break; }
        i++;
      }
      out += raw.slice(start, i);
      continue;
    }
    if (c === "-" || (c >= "0" && c <= "9")) {
      const start = i;
      if (raw[i] === "-") i++;
      while (i < raw.length && raw[i] >= "0" && raw[i] <= "9") i++;
      if (raw[i] === "." || raw[i] === "e" || raw[i] === "E") {
        while (i < raw.length && /[0-9.eE+-]/.test(raw[i])) i++;
        out += raw.slice(start, i);
        continue;
      }
      const lit = raw.slice(start, i);
      out += Number.isSafeInteger(Number(lit)) ? lit : JSON.stringify(BIGINT_SENTINEL + lit);
      continue;
    }
    out += c;
    i++;
  }
  return out;
}

// stringifyPreservingBigInts is the write half. JSON.stringify throws on
// a BigInt rather than guessing, so each one is serialized through the
// same sentinel and then unquoted, emitting an exact integer literal.
//
// Without this, a task that merely reads a 64-bit id and returns the row
// unchanged would fail at output having succeeded at input -- an
// asymmetry that would make the input fix useless in the common case.
//
// Bytes get the form readBytes reads. They are taken from the object that holds
// them, because a Buffer has already been turned into something else in v.
function stringifyPreservingBigInts(value) {
  const json = JSON.stringify(value, function (k, v) {
    if (typeof v === "bigint") return BIGINT_SENTINEL + v.toString();
    const held = this[k];
    if (held instanceof Uint8Array) {
      const bytes = Buffer.from(held.buffer, held.byteOffset, held.byteLength);
      return { $bptd: "bytes", value: bytes.toString("base64") };
    }
    return v;
  });
  if (json === undefined) return json;
  // Unquote the sentinel strings back into bare integer literals. The
  // pattern is anchored to the sentinel, which cannot appear in ordinary
  // data, and the digits are the only thing between it and the closing
  // quote.
  return json.replace(
    /"\s\\u0000brokoli:bigint:(-?\d+)"/g,
    (_m, digits) => digits,
  );
}

// findNonFinite returns {path, name} for the first non-finite number under
// value, or null. JSON.stringify writes NaN/Infinity as null, silently
// corrupting the value, so this locates the field (e.g. result[3].score) to
// name it in the failure. BigInts are typeof "bigint", never a number here,
// and are always finite.
function findNonFinite(value, path) {
  if (typeof value === "number") {
    if (Number.isFinite(value)) return null;
    const name = Number.isNaN(value) ? "NaN" : value > 0 ? "Infinity" : "-Infinity";
    return { path, name };
  }
  if (Array.isArray(value)) {
    for (let idx = 0; idx < value.length; idx++) {
      const found = findNonFinite(value[idx], `${path}[${idx}]`);
      if (found !== null) return found;
    }
    return null;
  }
  if (value !== null && typeof value === "object" && !ArrayBuffer.isView(value)) {
    for (const [k, v] of Object.entries(value)) {
      const found = findNonFinite(v, `${path}.${k}`);
      if (found !== null) return found;
    }
    return null;
  }
  return null;
}

// writeDatasetOutput serializes rows to NDJSON in stagingDir and
// describes them by reference.
//
// The declared interface, not the value's runtime shape, is what says a
// port is a dataset (see the invocation descriptor's output_kind), so a
// task that declared one and returned something that is not an iterable
// of row objects is a contract violation with a precise message rather
// than a confusing serialization error. Async iterables are accepted
// too -- a Node task streaming rows is idiomatic, and refusing it would
// make the adapter worse than the language it wraps.
//
// Size and checksum are computed from the bytes actually written, in
// the same pass, so the worker's own verification (ADR-033 section 7
// rule 6) compares against what is really on disk.
async function writeDatasetOutput(stagingDir, rows) {
  if (rows === null || typeof rows !== "object" || (!rows[Symbol.iterator] && !rows[Symbol.asyncIterator])) {
    throw new TypeError(
      `task declares a dataset output but returned ${rows === null ? "null" : typeof rows}; expected an iterable of row objects`,
    );
  }
  const full = path.join(stagingDir, DATASET_FILENAME);
  const hash = crypto.createHash("sha256");
  const handle = fs.openSync(full, "w");
  let size = 0;
  let i = 0;
  try {
    for await (const row of rows) {
      if (row === null || typeof row !== "object" || Array.isArray(row)) {
        throw new TypeError(
          `task declares a dataset output but row ${i} is ${row === null ? "null" : typeof row}; every row must be an object`,
        );
      }
      // JSON.stringify turns NaN/Infinity into null, silently corrupting the
      // value. Locate the offending field first so the failure names it,
      // rather than writing a wrong number downstream.
      const bad = findNonFinite(row, `result[${i}]`);
      if (bad !== null) {
        throw new TypeError(`${bad.path} is ${bad.name}, expected a finite number`);
      }
      const line = Buffer.from(stringifyPreservingBigInts(row) + "\n", "utf8");
      fs.writeSync(handle, line);
      hash.update(line);
      size += line.length;
      i++;
    }
  } finally {
    fs.closeSync(handle);
  }
  return {
    kind: "dataset",
    path: DATASET_FILENAME,
    codec: "ndjson/v1",
    size_bytes: size,
    checksum: "sha256:" + hash.digest("hex"),
  };
}

const ARTIFACT_FILENAME = "result.bin";

// writeArtifactOutput writes opaque bytes to stagingDir and describes
// them by reference. A task declaring an artifact output returns the
// bytes themselves -- a Buffer/TypedArray, or a string encoded UTF-8.
// Anything else is a contract violation named precisely, since
// "expected bytes, got object" is the only form of that error an author
// can act on.
function writeArtifactOutput(stagingDir, payload, mediaType) {
  let buf;
  if (typeof payload === "string") {
    buf = Buffer.from(payload, "utf8");
  } else if (Buffer.isBuffer(payload)) {
    buf = payload;
  } else if (ArrayBuffer.isView(payload) || payload instanceof ArrayBuffer) {
    buf = Buffer.from(payload.buffer ?? payload);
  } else {
    throw new TypeError(
      `task declares an artifact output but returned ${payload === null ? "null" : typeof payload}; expected bytes or a string`,
    );
  }
  fs.writeFileSync(path.join(stagingDir, ARTIFACT_FILENAME), buf);
  return {
    kind: "artifact",
    path: ARTIFACT_FILENAME,
    // The manifest has no media_type field, so an artifact states its
    // media type in codec -- see the engine's artifactMediaType.
    codec: mediaType || "application/octet-stream",
    size_bytes: buf.length,
    checksum: "sha256:" + crypto.createHash("sha256").update(buf).digest("hex"),
  };
}

// writeCollectionOutput describes separately addressable items, each by
// its own contract. A task declaring a collection returns a Map, a plain
// object, or an iterable of [key, value] pairs. The key is what makes an
// item separately addressable (ADR-032 section 6), so it is required
// rather than derived from position -- positional identity is exactly
// what a key exists to replace.
//
// Buffer/TypedArray items become artifacts, each staged as its own file
// with its own checksum; everything else is an inline scalar.
function writeCollectionOutput(stagingDir, items, mediaType) {
  let pairs;
  if (items instanceof Map) {
    pairs = [...items.entries()];
  } else if (Array.isArray(items)) {
    pairs = items;
  } else if (items && typeof items === "object") {
    pairs = Object.entries(items);
  } else {
    throw new TypeError(
      `task declares a collection output but returned ${items === null ? "null" : typeof items}; expected a Map, object, or iterable of [key, value] pairs`,
    );
  }

  const out = pairs.map(([key, value], i) => {
    if (key === undefined) {
      throw new TypeError(`task collection item ${i} has no key; a collection's items must be separately addressable`);
    }
    if (Buffer.isBuffer(value) || ArrayBuffer.isView(value)) {
      const buf = Buffer.isBuffer(value) ? value : Buffer.from(value.buffer ?? value);
      const name = `item-${i}.bin`;
      fs.writeFileSync(path.join(stagingDir, name), buf);
      return {
        kind: "artifact",
        path: name,
        codec: mediaType || "application/octet-stream",
        size_bytes: buf.length,
        checksum: "sha256:" + crypto.createHash("sha256").update(buf).digest("hex"),
        item_key: key,
      };
    }
    return { kind: "scalar", value, item_key: key };
  });
  return { kind: "collection", items: out };
}

// writeOutput writes what the task returned as the kind that its interface
// declares.
async function writeOutput(stagingDir, kind, mediaType, value) {
  switch (kind) {
    case "dataset":
      return writeDatasetOutput(stagingDir, value);
    case "artifact":
      return writeArtifactOutput(stagingDir, value, mediaType);
    case "collection":
      return writeCollectionOutput(stagingDir, value, mediaType);
    default:
      return { kind: "scalar", value: value === undefined ? null : value };
  }
}

// writeNamedOutputs writes the value of each output, for a task that names its
// outputs. Each has a folder of its own, so two of a kind do not take the same
// file name. An output that the task may leave out and does is not in the
// result.
async function writeNamedOutputs(stagingDir, ports, result) {
  const names = ports.map(({ port }) => port);
  if (result === null || typeof result !== "object" || Array.isArray(result) || result instanceof Map) {
    const got = result === null ? "null" : Array.isArray(result) ? "array" : result instanceof Map ? "Map" : typeof result;
    throw new TypeError(
      `the task declares the outputs ${names.join(", ")} and returned ${got}; expected an object with a value for each`,
    );
  }
  const unknown = Object.keys(result).filter((name) => !names.includes(name));
  if (unknown.length > 0) {
    throw new TypeError(
      `the task returned ${unknown.sort().join(", ")}, which is not an output that it declares (${names.join(", ")})`,
    );
  }
  const outputs = {};
  for (const { port: name, kind, media_type: mediaType, optional } of ports) {
    if (!Object.hasOwn(result, name) || result[name] === undefined) {
      if (optional) continue;
      throw new TypeError(`the task returned no value for its output '${name}'`);
    }
    const folder = path.join(stagingDir, name);
    fs.mkdirSync(folder, { recursive: true });
    let written;
    try {
      written = await writeOutput(folder, kind, mediaType, result[name]);
    } catch (err) {
      throw new TypeError(`output '${name}': ${err.message}`, { cause: err });
    }
    for (const file of [written, ...(written.items ?? [])]) {
      if (file.path !== undefined) file.path = `${name}/${file.path}`;
    }
    outputs[name] = written;
  }
  return outputs;
}

async function main() {
  const start = await readStartFrame();
  emit({
    type: "ready",
    protocol: PROTOCOL,
    adapter: ADAPTER,
    adapter_version: ADAPTER_VERSION,
    capabilities: [],
  });

  let inv;
  let modulePath;
  try {
    inv = loadInvocation(start.invocation_path);
    modulePath = resolveModuleFile(inv.module_roots ?? [], inv.module);
  } catch (err) {
    fail("contract_violation", "invalid_invocation", err.message);
    process.exit(1);
  }

  const args = { ...(inv.kwargs ?? {}) };
  for (const { port, path } of inv.inputs ?? []) {
    try {
      args[port] = readInputRows(path);
    } catch (err) {
      fail("contract_violation", "invalid_input", `input '${port}': ${err.message}`);
      process.exit(1);
    }
  }

  let result;
  try {
    const mod = await import(pathToFileURL(modulePath).href);
    // `mod.default?.[symbol]` covers a CommonJS bundle, whose exports
    // arrive under default rather than as namespace members.
    const fn = mod[inv.symbol] ?? mod.default?.[inv.symbol];
    if (typeof fn !== "function") {
      fail(
        "contract_violation",
        "symbol_not_callable",
        `module '${inv.module}' has no callable export named '${inv.symbol}'`,
      );
      process.exit(1);
    }
    result = await fn(args);
  } catch (err) {
    fail("user_code", "task_raised", err && err.stack ? err.stack : String(err));
    process.exit(1);
  }

  try {
    fs.mkdirSync(start.output_staging_dir, { recursive: true });
    const outputs = inv.outputs
      ? await writeNamedOutputs(start.output_staging_dir, inv.outputs, result)
      : { result: await writeOutput(start.output_staging_dir, inv.output_kind, inv.output_media_type, result) };
    fs.writeFileSync(
      start.result_path,
      stringifyPreservingBigInts({
        contract: "brokoli.task-result/v1",
        interface_digest: inv.interface_digest,
        outputs,
      }),
      "utf8",
    );
  } catch (err) {
    fail("contract_violation", "result_write_failed", err.message);
    process.exit(1);
  }

  emit({ type: "completed" });
}

await main();
