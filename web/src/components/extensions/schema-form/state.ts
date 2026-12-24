import { SECRET_MASKS, type FieldSchema, type Values } from "./types";
import { isVisible } from "./visibility";

export interface InitialState {
  values: Values;
  secretsSet: Set<string>;
}

export function groupValues(value: unknown): Values | undefined {
  return value && typeof value === "object" && !Array.isArray(value) ? (value as Values) : undefined;
}

export function isEmptyValue(value: unknown): boolean {
  return value == null || value === "" || (Array.isArray(value) && value.length === 0);
}

/** An optional group participates when it has a visible setting or a stored secret. */
export function hasGroupValue(
  schema: FieldSchema,
  values: Values,
  secretsSet: ReadonlySet<string>,
  prefix: string,
): boolean {
  return Object.entries(schema.properties ?? {}).some(([name, field]) => {
    if (field.readOnly || !isVisible(field, values)) return false;
    const value = values[name];
    const path = `${prefix}.${name}`;
    if (field.type === "object" && field.properties) {
      return hasGroupValue(field, groupValues(value) ?? {}, secretsSet, path);
    }
    return !isEmptyValue(value) || Boolean(field["x-secret"] && secretsSet.has(path));
  });
}

/**
 * Split the server value into form state and the set of stored secrets. The
 * server never returns a secret, only a mask: the mask is dropped here so it
 * can never land in an input or in the DOM.
 */
export function initialState(schema: FieldSchema, value: Values | undefined): InitialState {
  const secretsSet = new Set<string>();
  const walk = (s: FieldSchema, src: Values | undefined, prefix: string): Values => {
    const out: Values = {};
    for (const [name, f] of Object.entries(s.properties ?? {})) {
      const path = prefix ? `${prefix}.${name}` : name;
      const raw = src?.[name];
      if (f.type === "object" && f.properties) {
        const nested = groupValues(raw);
        const initialized = walk(f, nested, path);
        if (nested || s.required?.includes(name) || Object.keys(initialized).length > 0) {
          out[name] = initialized;
        }
      } else if (f["x-secret"]) {
        if (typeof raw === "string" && SECRET_MASKS.includes(raw)) secretsSet.add(path);
        // a secret draft always starts empty
      } else if (raw !== undefined) {
        out[name] = raw;
      } else if (f.default !== undefined) {
        out[name] = f.default;
      }
    }
    return out;
  };
  return { values: walk(schema, value, ""), secretsSet };
}

/**
 * Payload for the server: visible fields only; a secret is sent only when the
 * user typed a new one (stored secrets are omitted and stay as they are).
 */
export function buildPayload(
  schema: FieldSchema,
  values: Values,
  secretsSet: ReadonlySet<string> = new Set(),
  prefix = "",
): Values {
  const out: Values = {};
  for (const [name, f] of Object.entries(schema.properties ?? {})) {
    if (!isVisible(f, values)) continue;
    if (f.readOnly) continue; // derived by the server (e.g. bot_username): never written back
    const v = values[name];
    if (f.type === "object" && f.properties) {
      const nested = groupValues(v) ?? {};
      const path = prefix ? `${prefix}.${name}` : name;
      if (schema.required?.includes(name) || hasGroupValue(f, nested, secretsSet, path)) {
        out[name] = buildPayload(f, nested, secretsSet, path);
      }
    } else if (f["x-secret"]) {
      if (typeof v === "string" && v !== "") out[name] = v;
    } else if (v !== undefined && v !== "") {
      out[name] = v;
    } else if (v === undefined && f.type === "boolean" && schema.required?.includes(name)) {
      out[name] = false; // an untouched required toggle shows "off"; send what the user sees
    }
  }
  return out;
}

/** Whether the user typed a new secret anywhere in the form: initialState drops secrets, so it cannot see this.
 *  A draft seeded from the server value must go through initialState first, so that a stored mask never reads as typed. */
export function hasTypedSecret(schema: FieldSchema, values: Values | undefined): boolean {
  return Object.entries(schema.properties ?? {}).some(([name, f]) => {
    const v = values?.[name];
    if (f.type === "object" && f.properties) return hasTypedSecret(f, v && typeof v === "object" ? (v as Values) : undefined);
    return !!f["x-secret"] && typeof v === "string" && v !== "";
  });
}

export function setAtPath(values: Values, path: string[], next: unknown): Values {
  const [first, ...rest] = path;
  const head = first as string;
  if (rest.length === 0) return { ...values, [head]: next };
  const child = (values[head] && typeof values[head] === "object" ? values[head] : {}) as Values;
  return { ...values, [head]: setAtPath(child, rest, next) };
}
