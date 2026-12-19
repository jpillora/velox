const crypto = require("crypto");
const merkle = require("./merkle");
const {parsePath, normalizePaths, MAX_PATHS, MAX_TARGET} = require("../client/selective-path");

function decodePaths(text) {
  const value = JSON.parse(text);
  if (Array.isArray(value)) return normalizePaths(value);
  if (!value || typeof value !== "object") throw new Error("velox: invalid path groups");
  const paths = [];
  for (const prefix of Object.keys(value)) {
    const suffixes = value[prefix];
    if (!Array.isArray(suffixes) || !suffixes.length || paths.length + suffixes.length > MAX_PATHS) {
      throw new Error("velox: invalid path group size");
    }
    for (const suffix of suffixes) {
      if (!suffix || typeof suffix !== "string") throw new Error("velox: invalid path suffix");
      paths.push(prefix + suffix);
    }
  }
  if (!paths.length) throw new Error("velox: empty path groups");
  return normalizePaths(paths);
}

// null selects the entire branch, even when a descendant was requested too.
function compile(partsList) {
  const tree = new Map();
  for (const parts of partsList) {
    let node = tree;
    for (let i = 0; i < parts.length; i++) {
      const key = parts[i];
      if (node.get(key) === null) break;
      if (i === parts.length - 1) node.set(key, null);
      else if (!node.has(key)) node.set(key, new Map());
      node = node.get(key);
    }
  }
  return tree;
}

// Descend the published Merkle tree until reaching an opaque leaf. Parse
// that leaf once for all descendants. Undefined distinguishes missing from null.
function walk(tree, single, node, value) {
  if (!tree) return node ? merkle.valueOf(node) : value;
  if (node && node.kind === merkle.LEAF) {
    value = JSON.parse(node.raw);
    node = null;
  }
  if (!node && (value === null || typeof value !== "object")) return;
  const array = node ? node.kind === merkle.ARRAY : Array.isArray(value);
  const source = node ? (array ? node.kids : node.byKey) : value;
  let result;
  for (const [key, subtree] of tree) {
    if (array !== (typeof key === "number") || !Object.prototype.hasOwnProperty.call(source, key)) continue;
    const child = node ? walk(subtree, single, source[key]) : walk(subtree, single, null, source[key]);
    if (single) return child;
    if (child === undefined) continue;
    if (!result) result = array ? [] : Object.create(null);
    result[key] = child;
  }
  return result;
}

function projectTree(tree, single, node, value) {
  const result = walk(tree, single, node, value);
  if (result !== undefined) return JSON.stringify(result);
  if (single || (!node && value === null)) return "null";
  return (node ? node.kind === merkle.ARRAY : Array.isArray(value)) ? "[]" : "{}";
}

function project(json, parts) {
  return projectTree(compile([parts]), true, null, JSON.parse(json));
}

function projectMany(json, partsList) {
  return projectTree(compile(partsList), false, null, JSON.parse(json));
}

// Bound retention even when arbitrary requests arrive between state changes.
function projectionFor(state, selection) {
  const {key, tree, single} = selection;
  let cache = state.projections;
  if (!cache || cache.version !== state.version) {
    cache = state.projections = {version: state.version, entries: new Map(), bytes: 0};
  }
  if (cache.entries.has(key)) return cache.entries.get(key);
  const body = projectTree(tree, single, state.root, state.root ? undefined : JSON.parse(state.json));
  const root = crypto.createHash("sha256").update(key).update("\0").update(body).digest("hex").slice(0, 32);
  const projection = {body, root};
  const size = Buffer.byteLength(key) + Buffer.byteLength(body);
  if (cache.entries.size < 64 && cache.bytes + size <= 8 * 1024 * 1024) {
    cache.entries.set(key, projection);
    cache.bytes += size;
  }
  return projection;
}

module.exports = {parsePath, normalizePaths, decodePaths, compile, project, projectMany, projectionFor, MAX_TARGET};
