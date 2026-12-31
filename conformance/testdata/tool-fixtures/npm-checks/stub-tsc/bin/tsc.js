#!/usr/bin/env node
// A tiny, platform-free stand-in for the TypeScript compiler, used only by this fixture so that
// the npm catalogue actions can be tested offline on any OS and architecture without vendoring a
// real compiler. It understands exactly one statement shape,
//
//   export const <name>: <number|string|boolean> = <literal>;
//
// which is all the fixture's sources use. Anything else is reported as an error (TS9999) and is
// never skipped silently.
//
// The surface matches the parts of tsc the actions rely on, measured against a real tsc 7.0.2:
//   tsc --noEmit  reads tsconfig.json, prints "file(line,col): error TSnnnn: text" per error, writes
//                 nothing, and exits 1 when there are errors, 0 when there are none.
//   tsc           also writes <outDir>/<file>.js as CommonJS, and exits 2 when there are errors
//                 (noEmitOnError is false, so the output is still written), 0 when there are none.
"use strict";

const fs = require("fs");
const path = require("path");

const STATEMENT = /^export const ([A-Za-z_$][\w$]*): (number|string|boolean) = (.+);$/;
const NUMBER = /^-?\d+(\.\d+)?$/;
const STRING = /^"(?:[^"\\]|\\.)*"$/;
const BOOLEAN = /^(true|false)$/;

const EXIT_OK = 0;
const EXIT_NO_EMIT_ERRORS = 1;
const EXIT_EMITTED_ERRORS = 2;

function literalType(text) {
  if (NUMBER.test(text)) return "number";
  if (STRING.test(text)) return "string";
  if (BOOLEAN.test(text)) return "boolean";
  return null;
}

function collect(dir, out) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true }).sort((a, b) => (a.name < b.name ? -1 : 1))) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) collect(full, out);
    else if (entry.name.endsWith(".ts") && !entry.name.endsWith(".d.ts")) out.push(full);
  }
}

// compile checks one source file and returns its diagnostics and its CommonJS output.
function compile(file, display) {
  const diagnostics = [];
  const exported = [];
  const lines = fs.readFileSync(file, "utf8").split("\n");
  lines.forEach((line, i) => {
    if (line.trim() === "") return;
    const m = STATEMENT.exec(line);
    if (!m) {
      diagnostics.push(`${display}(${i + 1},1): error TS9999: the stand-in compiler does not understand this statement.`);
      return;
    }
    const [, name, declared, literal] = m;
    const actual = literalType(literal.trim());
    if (actual === null) {
      diagnostics.push(`${display}(${i + 1},${line.indexOf(literal) + 1}): error TS9999: the stand-in compiler does not understand this expression.`);
      return;
    }
    if (actual !== declared) {
      diagnostics.push(`${display}(${i + 1},${line.indexOf(name) + 1}): error TS2322: Type '${actual}' is not assignable to type '${declared}'.`);
    }
    exported.push({ name, literal: literal.trim() });
  });
  let js = '"use strict";\nObject.defineProperty(exports, "__esModule", { value: true });\n';
  if (exported.length > 0) {
    js += exported.map((e) => `exports.${e.name}`).reverse().join(" = ") + " = void 0;\n";
    for (const e of exported) js += `exports.${e.name} = ${e.literal};\n`;
  }
  return { diagnostics, js };
}

function main(argv) {
  const noEmit = argv.includes("--noEmit");
  let config;
  try {
    config = JSON.parse(fs.readFileSync("tsconfig.json", "utf8"));
  } catch (err) {
    console.log(`error TS5083: Cannot read file 'tsconfig.json': ${err.message}`);
    return EXIT_NO_EMIT_ERRORS;
  }
  const options = config.compilerOptions || {};
  const rootDir = options.rootDir || ".";
  const outDir = options.outDir || ".";
  const files = [];
  for (const include of config.include || ["."]) {
    if (fs.existsSync(include)) collect(include, files);
  }
  let errors = 0;
  for (const file of files) {
    const display = path.relative(".", file).split(path.sep).join("/");
    const { diagnostics, js } = compile(file, display);
    for (const d of diagnostics) console.log(d);
    errors += diagnostics.length;
    if (!noEmit && !(options.noEmitOnError && diagnostics.length > 0)) {
      const target = path.join(outDir, path.relative(rootDir, file).replace(/\.ts$/, ".js"));
      fs.mkdirSync(path.dirname(target), { recursive: true });
      fs.writeFileSync(target, js);
    }
  }
  if (errors === 0) return EXIT_OK;
  return noEmit ? EXIT_NO_EMIT_ERRORS : EXIT_EMITTED_ERRORS;
}

process.exitCode = main(process.argv.slice(2));
