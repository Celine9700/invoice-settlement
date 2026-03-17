// Compiles contracts/src with the pinned solc and writes ../artifacts.
// `node build.js --check` compiles and fails if the committed files differ.
const fs = require("fs");
const path = require("path");
const solc = require("solc");

const src = path.join(__dirname, "src");
const out = path.join(__dirname, "..", "artifacts");
const names = fs.readdirSync(src).filter((f) => f.endsWith(".sol")).sort();
const sources = Object.fromEntries(
  names.map((f) => ["src/" + f, { content: fs.readFileSync(path.join(src, f), "utf8") }]));
const input = {
  language: "Solidity",
  sources,
  settings: {
    evmVersion: "cancun",
    optimizer: { enabled: true, runs: 200 },
    outputSelection: { "*": { "*": ["abi", "evm.bytecode.object"] } },
  },
};
const res = JSON.parse(solc.compile(JSON.stringify(input), {
  import: (p) => {
    try { return { contents: fs.readFileSync(path.join(__dirname, "node_modules", p), "utf8") }; }
    catch (e) { return { error: String(e) }; }
  },
}));
// Fail on warnings in our contracts. Ignore warnings from the pinned
// OpenZeppelin release because we don't maintain that code.
const problems = (res.errors || []).filter((e) => e.severity === "error" ||
  (e.severity === "warning" && (e.sourceLocation?.file ?? "src/").startsWith("src/")));
if (problems.length) {
  console.error(problems.map((e) => e.formattedMessage).join("\n"));
  process.exit(1);
}
const check = process.argv.includes("--check");
let stale = 0;
for (const f of names) {
  const name = f.replace(".sol", "");
  const c = res.contracts["src/" + f][name];
  const text = JSON.stringify({ solc: solc.version(), abi: c.abi, bytecode: "0x" + c.evm.bytecode.object }, null, 1) + "\n";
  const file = path.join(out, name + ".json");
  if (!check) fs.writeFileSync(file, text);
  else if (!fs.existsSync(file) || fs.readFileSync(file, "utf8") !== text) {
    console.error("stale artifact: " + name);
    stale++;
  }
}
if (stale) process.exit(1);
console.log((check ? "artifacts match sources: " : "compiled: ") + names.join(" "));
