// JavaScript evaluated inside the QuickJS VM before a `code` script runs.
//
// Adapted from @earendil-works/pi-codemode 1.5.0 (runtime/prelude-source.js and runtime/vm.js),
// MIT License, Copyright (c) Earendil Works. See LICENSE-pi-codemode in this directory.
//
// Evaluates to a function (bridge, toolsJson, globalsJson, configJson) => { settle, run, stalled }.
//
// - bridge(kind, a, b, c) is the only way out of the VM. kind is "call" or "global" (id, name,
//   argsJson), "output" ("text" | "console", text) or ("image", data, mimeType), or "done"
//   (ok, valueJsonOrErrorJson).
// - toolsJson lists { name, js, description }: tools[js] and tools[name] call the tool, and
//   ALL_TOOLS lists { name: js, description }.
// - globalsJson lists { name, spread }: `a.b` names are grouped into a frozen `a` object.
// - configJson is { startedAt, seed }: the script's clock starts at startedAt (ms) and only moves
//   when it is handed a result, to that result's `at`. Math.random draws from a PRNG over seed.
//   Time is UTC. WeakRef and FinalizationRegistry do not exist. So a script given the same
//   results in the same order makes the same calls, and can be replayed after a restart.
// - settle(id, ok, payload, hasPayload, at) settles call id: a JSON value, or an error message.
// - stalled() fails a script that waits while no call is pending: nothing can resume it.
(function (bridge, toolsJson, globalsJson, configJson) {
	"use strict";

	const config = JSON.parse(configJson);
	let clockNow = Number(config.startedAt);

	// --- What would make two runs differ: fixed before anything is frozen. ---

	// mulberry32: one 32-bit draw per call.
	let seedState = config.seed >>> 0;
	function random() {
		seedState = (seedState + 0x6d2b79f5) >>> 0;
		let value = Math.imul(seedState ^ (seedState >>> 15), 1 | seedState);
		value = (value + Math.imul(value ^ (value >>> 7), 61 | value)) ^ value;
		return ((value ^ (value >>> 14)) >>> 0) / 4294967296;
	}
	Object.defineProperty(Math, "random", { value: random, writable: true, enumerable: false, configurable: true });

	delete globalThis.WeakRef;
	delete globalThis.FinalizationRegistry;

	// Date reads the script's clock, and local time is UTC whatever the host's zone is.
	(function virtualDate() {
		const RealDate = Date;
		const proto = RealDate.prototype;
		const getTime = proto.getTime;
		const realUTC = RealDate.UTC;
		const realParse = RealDate.parse;
		const DAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
		const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
		const zoned = /(?:Z|[+-]\d{2}:?\d{2}|\bGMT\b|\bUTC\b|\bUT\b)\s*(?:\([^)]*\))?\s*$/i;
		const dateOnly = /^\s*[+-]?\d{4,6}(?:-\d{2}(?:-\d{2})?)?\s*$/;

		// A text without a zone is read by the engine in the host's zone: read it as UTC.
		function parse(text) {
			const string = String(text);
			const time = realParse(string);
			if (time !== time || zoned.test(string) || dateOnly.test(string)) return time;
			return time - new RealDate(time).getTimezoneOffset() * 60000;
		}

		function VirtualDate(...args) {
			if (new.target === undefined) return new VirtualDate().toString();
			let time;
			if (args.length === 0) {
				time = clockNow;
			} else if (args.length === 1) {
				let value = args[0];
				if (value instanceof RealDate) value = getTime.call(value);
				else if (value !== null && typeof value === "object") value = value.valueOf();
				time = typeof value === "string" ? parse(value) : Number(value);
			} else {
				time = realUTC(...args);
			}
			return Reflect.construct(RealDate, [time], new.target);
		}
		Object.defineProperty(VirtualDate, "name", { value: "Date" });
		Object.defineProperty(VirtualDate, "length", { value: 7 });
		Object.defineProperty(VirtualDate, "prototype", { value: proto, writable: false, enumerable: false, configurable: false });
		Object.defineProperty(proto, "constructor", { value: VirtualDate, writable: true, enumerable: false, configurable: true });
		const statics = { now: () => clockNow, parse, UTC: realUTC };
		for (const name of Object.keys(statics)) {
			Object.defineProperty(VirtualDate, name, { value: statics[name], writable: true, enumerable: false, configurable: true });
		}

		const method = (name, fn) =>
			Object.defineProperty(proto, name, { value: fn, writable: true, enumerable: false, configurable: true });
		for (const part of ["FullYear", "Month", "Date", "Day", "Hours", "Minutes", "Seconds", "Milliseconds"]) {
			const get = proto["getUTC" + part];
			method("get" + part, function () {
				return get.call(this);
			});
			if (part === "Day") continue;
			const set = proto["setUTC" + part];
			method("set" + part, function (...args) {
				return set.apply(this, args);
			});
		}
		method("getTimezoneOffset", function () {
			getTime.call(this);
			return 0;
		});
		const pad = (number, width = 2) => String(number).padStart(width, "0");
		const valid = (date) => getTime.call(date) === getTime.call(date);
		const year = (date) => {
			const y = proto.getUTCFullYear.call(date);
			return y < 0 ? "-" + pad(-y, 6) : pad(y, 4);
		};
		const dateText = (date) =>
			DAYS[proto.getUTCDay.call(date)] + " " + MONTHS[proto.getUTCMonth.call(date)] + " " + pad(proto.getUTCDate.call(date)) + " " + year(date);
		const timeText = (date) =>
			pad(proto.getUTCHours.call(date)) + ":" + pad(proto.getUTCMinutes.call(date)) + ":" + pad(proto.getUTCSeconds.call(date));
		const localeDate = (date) => proto.getUTCMonth.call(date) + 1 + "/" + proto.getUTCDate.call(date) + "/" + proto.getUTCFullYear.call(date);
		const localeTime = (date) => {
			const hours = proto.getUTCHours.call(date);
			return (hours % 12 || 12) + ":" + pad(proto.getUTCMinutes.call(date)) + ":" + pad(proto.getUTCSeconds.call(date)) + (hours < 12 ? " AM" : " PM");
		};
		const texts = {
			toString: (date) => dateText(date) + " " + timeText(date) + " GMT+0000 (Coordinated Universal Time)",
			toDateString: dateText,
			toTimeString: (date) => timeText(date) + " GMT+0000 (Coordinated Universal Time)",
			toLocaleString: (date) => localeDate(date) + ", " + localeTime(date),
			toLocaleDateString: localeDate,
			toLocaleTimeString: localeTime,
		};
		for (const name of Object.keys(texts)) {
			const render = texts[name];
			method(name, function () {
				return valid(this) ? render(this) : "Invalid Date";
			});
		}
		Object.defineProperty(globalThis, "Date", { value: VirtualDate, writable: true, enumerable: false, configurable: true });
	})();

	// Freeze every object reachable from the built-in globals, plus the intrinsics that are only
	// reachable from instances (iterator and generator prototypes, %TypedArray%).
	//
	// Freezing alone breaks ordinary code through the "override mistake": a data property that is
	// read-only on a prototype cannot be assigned on an instance either, so
	// this.name = "MyError" in an Error subclass would throw. Commonly overridden properties
	// become accessors whose setter defines an own property on the instance instead.
	(function lockdown() {
		const OVERRIDABLE = new Set(["constructor", "name", "message", "toString", "toLocaleString", "valueOf", "toJSON"]);
		const seen = new Set([globalThis]);
		const queue = [];
		const add = (value) => {
			if ((typeof value === "object" && value !== null) || typeof value === "function") {
				if (!seen.has(value)) {
					seen.add(value);
					queue.push(value);
				}
			}
		};

		function allowOverride(object, key, value, enumerable) {
			const { get, set } = Object.getOwnPropertyDescriptor(
				{
					get accessor() {
						return value;
					},
					set accessor(next) {
						if (this === object) {
							throw new TypeError("Cannot assign to read only property '" + String(key) + "' of a built-in");
						}
						if ((typeof this !== "object" || this === null) && typeof this !== "function") return;
						Object.defineProperty(this, key, { value: next, writable: true, enumerable: true, configurable: true });
					},
				},
				"accessor",
			);
			Object.defineProperty(object, key, { get, set, enumerable, configurable: false });
			add(get);
			add(set);
		}

		for (const key of Reflect.ownKeys(globalThis)) {
			const descriptor = Object.getOwnPropertyDescriptor(globalThis, key);
			add(descriptor.value);
			add(descriptor.get);
			add(descriptor.set);
			if ("value" in descriptor && descriptor.configurable) {
				Object.defineProperty(globalThis, key, { writable: false, configurable: false });
			}
		}
		add(Object.getPrototypeOf(function* () {}));
		add(Object.getPrototypeOf(async function () {}));
		add(Object.getPrototypeOf(async function* () {}));
		add(Object.getPrototypeOf(Int8Array));
		add(Object.getPrototypeOf([][Symbol.iterator]()));
		add(Object.getPrototypeOf(new Map()[Symbol.iterator]()));
		add(Object.getPrototypeOf(new Set()[Symbol.iterator]()));
		add(Object.getPrototypeOf(""[Symbol.iterator]()));
		add(Object.getPrototypeOf(/a/[Symbol.matchAll]("")));
		if (typeof Iterator === "function") {
			if (typeof Iterator.prototype.map === "function") add(Object.getPrototypeOf([].values().map((x) => x)));
			if (typeof Iterator.from === "function") add(Object.getPrototypeOf(Iterator.from({ next() {} })));
		}

		while (queue.length > 0) {
			const object = queue.pop();
			add(Object.getPrototypeOf(object));
			const descriptors = Object.getOwnPropertyDescriptors(object);
			for (const key of Reflect.ownKeys(descriptors)) {
				const descriptor = descriptors[key];
				if ("value" in descriptor) {
					add(descriptor.value);
					if (descriptor.writable && descriptor.configurable && (object === Object.prototype || OVERRIDABLE.has(key))) {
						allowOverride(object, key, descriptor.value, descriptor.enumerable);
					}
				} else {
					add(descriptor.get);
					add(descriptor.set);
				}
			}
			Object.freeze(object);
		}
	})();

	const stringify = JSON.stringify;
	const parse = JSON.parse;
	const promiseThen = Promise.prototype.then;
	const ErrorCtor = Error;
	const TypeErrorCtor = TypeError;
	const RangeErrorCtor = RangeError;
	const pending = new Map();
	let nextId = 1;
	let finished = false;
	// Thrown by exit() to unwind the script after it already reported success.
	const EXIT = Object.freeze({});

	const MAX_OUTPUT_CHARS = 16 * 1024 * 1024;
	const MAX_OUTPUT_ITEMS = 100000;
	// This prelude is placed at line PRELUDE_LINE and after, the script before it.
	const PRELUDE_LINE = Number(config.preludeLine);

	function done(ok, payload) {
		if (finished) return;
		finished = true;
		bridge("done", ok, payload);
	}

	function serialize(value) {
		return value === undefined ? undefined : stringify(value);
	}

	// QuickJS stacks list frames only. Prefix "Name: message" as V8 does, and drop this prelude's
	// frames: they are at line PRELUDE_LINE or later.
	function ownFrame(line) {
		if (!line.trim()) return false;
		const at = /:(\d+)(?::\d+)?\)?\s*$/.exec(line);
		return at === null || Number(at[1]) < PRELUDE_LINE;
	}
	function errorText(error) {
		const head = error.message ? error.name + ": " + error.message : String(error.name);
		const frames = typeof error.stack === "string" ? error.stack.split("\n").filter(ownFrame).slice(0, 20) : [];
		return [head, ...frames].join("\n");
	}

	function format(value) {
		if (typeof value === "string") return value;
		if (value instanceof ErrorCtor) return errorText(value);
		try {
			const json = stringify(value);
			return json === undefined ? String(value) : json;
		} catch {
			return String(value);
		}
	}

	// The host wants string fields. A script can set an error's name or message to anything, so
	// they are coerced, and a value whose coercion throws gets a placeholder.
	function describeError(error) {
		try {
			if (error instanceof ErrorCtor) {
				return stringify({ name: String(error.name), message: String(error.message), stack: errorText(error) });
			}
			return stringify({ message: String(format(error)) });
		} catch {
			return stringify({ message: "The script threw a value that cannot be described" });
		}
	}

	function caller(kind, name, spread) {
		return (...args) =>
			new Promise((resolve, reject) => {
				let json;
				try {
					json = serialize(spread ? args : args[0]);
				} catch (error) {
					reject(error);
					return;
				}
				const id = nextId++;
				pending.set(id, { resolve, reject });
				bridge(kind, id, name, json);
			});
	}

	const tools = Object.create(null);
	const allTools = [];
	for (const { name, js, description } of parse(toolsJson)) {
		const fn = caller("call", name, false);
		// The first tool wins when two names normalize to the same identifier.
		if (!(js in tools)) {
			tools[js] = fn;
			allTools.push(Object.freeze({ name: js, description }));
		}
		if (!(name in tools)) tools[name] = fn;
	}
	Object.freeze(tools);
	Object.freeze(allTools);

	// Reading a member that does not exist throws an error that names the close matches, instead of
	// a later "not a function". `in` checks still work.
	const comparable = (name) => name.toLowerCase().replace(/[^a-z0-9]/g, "");
	function guard(target, label, names, hint) {
		return new Proxy(target, {
			get(object, property, receiver) {
				if (typeof property !== "string" || property in object || property in Object.prototype || property === "then" || property === "toJSON") {
					return Reflect.get(object, property, receiver);
				}
				const wanted = comparable(property);
				const exact = names.filter((name) => comparable(name) === wanted);
				const close = exact.length > 0 ? exact : names.filter((name) => wanted && (comparable(name).includes(wanted) || wanted.includes(comparable(name))));
				let message = label + "." + property + " does not exist.";
				if (close.length > 0) message += " Did you mean " + close.slice(0, 5).map((name) => label + "." + name).join(", ") + "?";
				else if (names.length <= 20) message += " Available: " + (names.length > 0 ? names.join(", ") : "none") + ".";
				if (hint) message += " " + hint;
				throw new TypeErrorCtor(message);
			},
		});
	}
	const toolsProxy = guard(tools, "tools", allTools.map((tool) => tool.name), "ALL_TOOLS lists every tool; searchTools(query) finds tools by topic.");

	const namespaces = new Map();
	for (const { name, spread } of parse(globalsJson)) {
		const fn = caller("global", name, spread);
		const dot = name.indexOf(".");
		if (dot === -1) {
			Object.defineProperty(globalThis, name, { value: fn, enumerable: true });
			continue;
		}
		const namespace = name.slice(0, dot);
		if (!namespaces.has(namespace)) namespaces.set(namespace, Object.create(null));
		namespaces.get(namespace)[name.slice(dot + 1)] = fn;
	}
	for (const [namespace, members] of namespaces) {
		Object.freeze(members);
		Object.defineProperty(globalThis, namespace, { value: guard(members, namespace, Object.keys(members)), enumerable: true });
	}

	let outputChars = 0;
	let outputItems = 0;

	// Past the output limits the script fails: done() reports the error, so catching it does not
	// resume output, and the host ends the script.
	function output(kind, data, mimeType) {
		if (finished) return;
		outputChars += data.length;
		outputItems++;
		if (outputChars > MAX_OUTPUT_CHARS || outputItems > MAX_OUTPUT_ITEMS) {
			const error = new RangeErrorCtor(
				"script output exceeded the limit of " + MAX_OUTPUT_CHARS + " characters or " + MAX_OUTPUT_ITEMS +
					" text(), image(), and console calls. Print a summary instead, or keep large data in store.",
			);
			done(false, describeError(error));
			throw error;
		}
		bridge("output", kind, data, mimeType === undefined ? "" : mimeType);
	}

	// Primitives become their string form, everything else JSON.
	function outputText(value) {
		if (value === undefined || value === null || (typeof value !== "object" && typeof value !== "function")) {
			return String(value);
		}
		const json = stringify(value);
		return json === undefined ? String(value) : json;
	}

	function text(value) {
		let rendered;
		try {
			rendered = outputText(value);
		} catch (error) {
			throw new TypeErrorCtor(error instanceof ErrorCtor ? error.message : String(error));
		}
		output("text", rendered);
	}

	const IMAGE_EXPECTS = 'image expects a non-empty base64 data URL string, an object with image_url, or an image block { type: "image", data, mimeType }';

	function imageUrl(value) {
		if (typeof value === "string") return value;
		if (typeof value !== "object" || value === null || Array.isArray(value)) throw new TypeErrorCtor(IMAGE_EXPECTS);
		if (value.image_url !== undefined) {
			if (typeof value.image_url !== "string") throw new TypeErrorCtor(IMAGE_EXPECTS);
			return value.image_url;
		}
		if (typeof value.type !== "string") throw new TypeErrorCtor(IMAGE_EXPECTS);
		if (value.type !== "image") throw new TypeErrorCtor('image only accepts image blocks, got "' + value.type + '"');
		if (typeof value.data !== "string" || value.data === "") throw new TypeErrorCtor("image expected image block data");
		if (value.data.toLowerCase().startsWith("data:")) return value.data;
		return "data:;base64," + value.data;
	}

	// Base64 of the signatures of the formats providers accept inline (PNG, JPEG except
	// JPEG-LS, GIF, "RIFF....WEBP"). Signatures start at byte 0, so their encodings are prefixes.
	const IMAGE_SIGNATURES = [
		["image/png", /^iVBORw0KGg/],
		["image/jpeg", /^[/]9j[/](?!9)/],
		["image/gif", /^R0lGOD[dl]h/],
		["image/webp", /^UklG.{8}RUJQ/],
	];

	function image(value) {
		const url = imageUrl(value);
		if (url === "") throw new TypeErrorCtor(IMAGE_EXPECTS);
		const colon = url.indexOf(":");
		const scheme = colon === -1 ? "" : url.slice(0, colon).toLowerCase();
		if (scheme === "http" || scheme === "https") {
			throw new TypeErrorCtor("remote image URLs are not supported. Pass a base64 data URL instead");
		}
		const comma = url.indexOf(",");
		const header = comma === -1 ? [] : url.slice(colon + 1, comma).split(";");
		if (scheme !== "data" || comma === -1 || header.slice(1).every((part) => part.toLowerCase() !== "base64")) {
			throw new TypeErrorCtor("invalid image. Pass a base64 data URL instead");
		}
		// Line breaks from wrapped base64 are dropped. The declared type is ignored in favor of the
		// detected one, as providers reject mismatches.
		const data = url.slice(comma + 1).replace(/\s+/g, "");
		if (data.length % 4 !== 0 || !/^[A-Za-z0-9+/]+={0,2}$/.test(data)) {
			throw new TypeErrorCtor("invalid image. The image data is not valid base64 (truncated or corrupted?)");
		}
		const signature = IMAGE_SIGNATURES.find(([, pattern]) => pattern.test(data.slice(0, 16)));
		if (!signature) throw new TypeErrorCtor("invalid image. The image data is not a PNG, JPEG, GIF, or WebP image");
		output("image", data, signature[0]);
	}

	function exit() {
		done(true, undefined);
		throw EXIT;
	}

	const console = {};
	for (const level of ["log", "info", "warn", "error", "debug"]) {
		console[level] = (...args) => {
			output("console", args.map(format).join(" "));
		};
	}
	Object.freeze(console);

	Object.defineProperty(globalThis, "tools", { value: toolsProxy, enumerable: true });
	Object.defineProperty(globalThis, "ALL_TOOLS", { value: allTools, enumerable: true });
	Object.defineProperty(globalThis, "console", { value: console, enumerable: true });
	Object.defineProperty(globalThis, "text", { value: text, enumerable: true });
	Object.defineProperty(globalThis, "image", { value: image, enumerable: true });
	Object.defineProperty(globalThis, "exit", { value: exit, enumerable: true });

	return Object.freeze({
		settle(id, ok, payload, hasPayload, at) {
			// Never backwards: a restarted engine's clock may be behind the one that started the run.
			if (typeof at === "number" && at === at && at > clockNow) clockNow = at;
			const entry = pending.get(id);
			if (!entry) return;
			pending.delete(id);
			if (!ok) {
				const error = new ErrorCtor(payload);
				// The error is the host's: no frames of this prelude.
				Object.defineProperty(error, "stack", { value: "", writable: true, enumerable: false, configurable: true });
				entry.reject(error);
				return;
			}
			let value;
			try {
				value = hasPayload ? parse(payload) : undefined;
			} catch (error) {
				entry.reject(error);
				return;
			}
			entry.resolve(value);
		},
		run(fn) {
			let promise;
			try {
				promise = fn();
			} catch (error) {
				if (error !== EXIT) done(false, describeError(error));
				return;
			}
			promiseThen.call(
				promise,
				(value) => {
					let json;
					try {
						json = serialize(value);
					} catch (error) {
						done(false, describeError(error));
						return;
					}
					done(true, json);
				},
				(error) => {
					if (error === EXIT) return;
					done(false, describeError(error));
				},
			);
		},
		stalled() {
			if (finished || pending.size > 0) return false;
			done(
				false,
				stringify({
					name: "Error",
					message: "The script is waiting on a promise that can never settle: no call is pending, and timers do not exist here.",
				}),
			);
			return true;
		},
	});
})
