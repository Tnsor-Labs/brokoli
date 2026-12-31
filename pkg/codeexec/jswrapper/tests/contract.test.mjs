import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { executeContract } from "../contract.mjs";

function message(script, overrides = {}) {
  return {
    exec_id: "exec-1",
    script,
    config: { multiplier: 2 },
    params: { region: "eu" },
    input: { mode: "inline", columns: ["id"], rows: [{ id: 1 }] },
    output: { mode: "ndjson", path: "" },
    timeout_ms: 1000,
    ...overrides,
  };
}

test("runs inline scripts with the fixed namespace and top-level await", async () => {
  const output = await executeContract(message(`
    await sleep(-1);
    output_data = { columns: ["id", "value", "region"], rows: rows.map(row => ({ id: row.id, value: row.id * config.multiplier, region: params.region })) };
  `));
  assert.deepEqual(output, {
    mode: "inline",
    columns: ["id", "value", "region"],
    rows: [{ id: 1, value: 2, region: "eu" }],
    rows_written: 1,
  });
});

test("gives the declared parameters beside the text ones", async () => {
  const script = "output_data = { columns: ['both'], rows: [{ both: [params, parameters, parameters instanceof Object] }] };";
  const given = await executeContract(message(script, { task_params: { region: 0.5, list: [1] } }));
  assert.deepEqual(given.rows, [{ both: [{ region: "eu" }, { region: 0.5, list: [1] }, true] }]);
  const none = await executeContract(message(script));
  assert.deepEqual(none.rows, [{ both: [{ region: "eu" }, {}, true] }]);
});

test("takes a list or a generator of rows without their columns", async () => {
  const run = (value, overrides) => executeContract(message(`output_data = ${value};`, overrides));
  const list = await run('[{ b: 1, a: 2 }, { a: 3, late: 4 }]');
  assert.deepEqual(list, { mode: "inline", columns: ["b", "a", "late"], rows: [{ b: 1, a: 2 }, { a: 3, late: 4 }], rows_written: 2 });
  assert.deepEqual((await run('(function* () { yield { id: 2 }; })()')).columns, ["id"]);
  assert.deepEqual((await run('(async function* () { yield { id: 2 }; })()')).rows, [{ id: 2 }]);
  const empty = await run("[]");
  assert.deepEqual([empty.columns, empty.rows], [["id"], []], "an empty list keeps the columns of the input");
  assert.deepEqual((await run("[]", { input: { mode: "none" } })).columns, []);
  const both = await run('Object.assign([7], { columns: ["id"], rows: [{ id: 5 }] })');
  assert.deepEqual([both.columns, both.rows], [["id"], [{ id: 5 }]], "an object that names its rows is not a list of them");
  await assert.rejects(run("[null]"), /row 1 of the output is not an object/);
  await assert.rejects(run("[{ id: 1 }, 7]"), /row 2 of the output is not an object/);
  await assert.rejects(run("[[1, 2]]"), /row 1 of the output is not an object/);
  await assert.rejects(run("'text'"), /output_data must be a list of rows/);
  await assert.rejects(run("({ columns: ['id'] })"), /output_data.rows must be an array/);
});

test("writes a list of rows to the file of the output", async (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "brokoli-rows-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const inputPath = path.join(dir, "in.ndjson");
  const outputPath = path.join(dir, "out.ndjson");
  fs.writeFileSync(inputPath, '{"id":1}\n{"id":2}\n');
  const staged = { input: { mode: "ndjson", path: inputPath, columns: ["id"] }, output: { mode: "ndjson", path: outputPath } };
  const output = await executeContract(message("output_data = rows.map((r) => ({ id: r.id, twice: r.id * 2 }));", staged));
  assert.deepEqual([output.mode, output.columns, output.rows_written], ["ndjson", ["id", "twice"], 2]);
  assert.equal(fs.readFileSync(outputPath, "utf8"), '{"id":1,"twice":2}\n{"id":2,"twice":4}\n');
});

test("honors mutable rows and drains generators", async () => {
  const mutated = await executeContract(message("rows[0].id = 7;"));
  assert.equal(mutated.rows[0].id, 7);
  const assigned = await executeContract(message("output_data.rows = [{ id: 9 }];"));
  assert.deepEqual(assigned.rows, [{ id: 9 }]);
  const generated = await executeContract(message(`
    output_data = { columns: ["id"], rows: (async function* () { yield { id: 2 }; yield { id: 3 }; })() };
  `));
  assert.deepEqual(generated.rows, [{ id: 2 }, { id: 3 }]);
});

test("streams NDJSON input afresh and writes constant-memory output", async (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "brokoli-js-contract-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const input = path.join(dir, "input.ndjson");
  const outputPath = path.join(dir, "output.ndjson");
  fs.writeFileSync(input, '{"id":1}\n\n{"id":2}\n');
  const output = await executeContract(message(`
    begin_emit(["id"]);
    for await (const row of rowsStream()) emit({ id: row.id * 2 });
  `, {
    input: { mode: "ndjson", columns: ["id"], path: input },
    output: { mode: "ndjson", path: outputPath },
  }));
  assert.deepEqual(output, { mode: "ndjson", path: outputPath, columns: ["id"], rows_written: 2 });
  assert.equal(fs.readFileSync(outputPath, "utf8"), '{"id":2}\n{"id":4}\n');

  const repeated = await executeContract(message(`
    const ids = [];
    for await (const row of rowsStream()) { row.id = 99; ids.push(row.id); }
    for await (const row of rowsStream()) ids.push(row.id);
    output_data = { columns: ["id"], rows: ids.map(id => ({ id })) };
  `, {
    input: { mode: "ndjson", columns: ["id"], path: input },
    output: { mode: "ndjson", path: outputPath },
  }));
  assert.equal(fs.readFileSync(repeated.path, "utf8"), '{"id":99}\n{"id":99}\n{"id":1}\n{"id":2}\n');

  const mutated = await executeContract(message("rows[0].id = 7;", {
    input: { mode: "ndjson", columns: ["id"], path: input },
    output: { mode: "ndjson", path: outputPath },
  }));
  assert.equal(fs.readFileSync(mutated.path, "utf8"), '{"id":7}\n{"id":2}\n');
});

test("begin_emit distinguishes empty output from passthrough", async () => {
  const output = await executeContract(message('begin_emit(["id"]);'));
  assert.deepEqual(output, { mode: "inline", columns: ["id"], rows: [], rows_written: 0 });
  const emitted = await executeContract(message('output_data = { columns: ["wrong"], rows: [{ wrong: true }] }; emit({ id: 2 });'));
  assert.deepEqual(emitted, { mode: "inline", columns: ["id"], rows: [{ id: 2 }], rows_written: 1 });
});

test("captures console levels and exposes only contractual host names", async () => {
  const logs = [];
  await executeContract(message(`
    console.log("hello", 1);
    console.warn("careful");
    console.error("bad");
    if (typeof process !== "undefined" || typeof require !== "undefined" || typeof setTimeout !== "undefined" || typeof Atomics !== "undefined") throw new Error("host capability leaked");
  `), { log: (level, value) => logs.push({ level, value }) });
  assert.deepEqual(logs, [
    { level: "info", value: "hello 1" },
    { level: "warning", value: "careful" },
    { level: "error", value: "bad" },
  ]);
  await assert.rejects(executeContract(message('sleep.constructor("return process")();')), /Code generation from strings disallowed/);
});

test("names user stacks and classifies ordinary RangeError as user code", async () => {
  await assert.rejects(executeContract(message('throw new RangeError("bad index");')), (error) => {
    assert.equal(error.kind, "user_exception");
    assert.match(error.cause.stack, /<code-node>/);
    return true;
  });
});

test("uses a fresh VM context for every execution", async () => {
  await executeContract(message("globalThis.leaked = 1;"));
  await assert.doesNotReject(executeContract(message('if (globalThis.leaked) throw new Error("leaked");')));
});

test("applies the frame deadline while draining output iterables", async () => {
  await assert.rejects(executeContract(message(`
    output_data = { columns: ["id"], rows: (async function* () { await sleep(100); yield { id: 1 }; })() };
  `, { timeout_ms: 20 })), (error) => {
    assert.equal(error.kind, "resource_limit");
    assert.match(error.message, /timed out/);
    return true;
  });
});

test("classifies output iterable failures as user exceptions", async () => {
  await assert.rejects(executeContract(message(`
    output_data = { columns: [], rows: (async function* () { throw new Error("iterator boom"); })() };
  `)), (error) => {
    assert.equal(error.kind, "user_exception");
    assert.match(error.message, /iterator boom/);
    return true;
  });
});

const everyByte = Buffer.from(Array.from({ length: 256 }, (_, i) => i));
const mark = (bytes) => ({ "$brokoli:bytes": Buffer.from(bytes).toString("base64") });
const binaryRows = [{ id: 1, v: mark(everyByte) }, { id: 2, v: mark("") }, { id: 3, v: null }, { id: 4, v: "text" }];

const binaryScripts = {
  "untouched": ["", binaryRows.map((row) => row.v)],
  "read": [`
    for (const row of rows.slice(0, 2)) if (!(row.v instanceof Uint8Array)) throw new Error(typeof row.v);
    if (rows[0].v.length !== 256 || rows[0].v.some((byte, i) => byte !== i)) throw new Error(String(rows[0].v));
  `, binaryRows.map((row) => row.v)],
  "edited": ["rows[0].v = rows[0].v.toReversed ? rows[0].v.toReversed() : new Uint8Array(rows[0].v).reverse();",
    [mark(Buffer.from(everyByte).reverse()), ...binaryRows.slice(1).map((row) => row.v)]],
  "a part of a larger array": ["output_data.rows = [{ v: rows[0].v.subarray(2, 4) }];", [mark([2, 3])]],
  "streamed": ["for await (const row of rowsStream()) if (row.v instanceof Uint8Array) emit({ v: row.v });",
    [mark(everyByte), mark("")]],
};

for (const [name, [script, want]] of Object.entries(binaryScripts)) {
  test(`a binary cell is a Uint8Array: ${name}`, async (t) => {
    const inline = await executeContract(message(script, { input: { mode: "inline", columns: ["id", "v"], rows: structuredClone(binaryRows) } }));
    assert.deepEqual(inline.rows.map((row) => row.v), want);

    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "brokoli-js-contract-"));
    t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
    const [input, output] = [path.join(dir, "input.ndjson"), path.join(dir, "output.ndjson")];
    fs.writeFileSync(input, binaryRows.map((row) => `${JSON.stringify(row)}\n`).join(""));
    await executeContract(message(script, {
      input: { mode: "ndjson", columns: ["id", "v"], path: input },
      output: { mode: "ndjson", path: output },
    }));
    assert.deepEqual(fs.readFileSync(output, "utf8").trim().split("\n").map((line) => JSON.parse(line).v), want);
  });
}

test("a text or an object that names the mark is not bytes", async () => {
  const rows = [{ v: JSON.stringify(mark("a")), o: { ...mark("a"), more: 1 } }];
  const output = await executeContract(message("if (typeof rows[0].v !== 'string') throw new Error();", { input: { mode: "inline", columns: ["v", "o"], rows } }));
  assert.deepEqual(output.rows, rows);
});
