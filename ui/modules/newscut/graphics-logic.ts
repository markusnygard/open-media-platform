// Formular zu einer Grafikvorlage (OGraf, Feld „schema“ des Manifests): DOM-frei, per `deno test` geprüft.

export interface Field {
  key: string;
  label: string;
  kind: "text" | "lines" | "number" | "bool" | "color" | "choice";
  options?: { value: unknown; label: string }[];
  integer?: boolean;
  min?: number;
  max?: number;
}

interface Property {
  type?: string;
  title?: string;
  gddType?: string;
  enum?: unknown[];
  minimum?: number;
  maximum?: number;
  default?: unknown;
  gddOptions?: { labels?: Record<string, string> };
}
export interface Schema {
  properties?: Record<string, Property>;
}

// Einfache Felder der Vorlage. Verschachtelte Felder erscheinen nicht; für sie gelten die Vorgaben der Vorlage.
export function formFields(schema: Schema | undefined): Field[] {
  return Object.entries(schema?.properties ?? {}).flatMap(([key, p]): Field[] => {
    const base = { key, label: p.title || key };
    if (Array.isArray(p.enum)) {
      return [{ ...base, kind: "choice", options: p.enum.map((value) => ({ value, label: p.gddOptions?.labels?.[String(value)] ?? String(value) })) }];
    }
    if (p.type === "boolean") return [{ ...base, kind: "bool" }];
    if (p.type === "number" || p.type === "integer") return [{ ...base, kind: "number", integer: p.type === "integer", min: p.minimum, max: p.maximum }];
    if (p.type === "string") return [{ ...base, kind: p.gddType === "color-rrggbb" ? "color" : p.gddType === "multi-line" ? "lines" : "text" }];
    return [];
  });
}

// Anfangswerte: gespeicherte Daten vor den Vorgaben der Vorlage. Felder ohne beides bleiben weg.
export function formData(schema: Schema | undefined, saved: Record<string, unknown> = {}): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const [key, p] of Object.entries(schema?.properties ?? {})) if (p.default !== undefined) out[key] = p.default;
  return { ...out, ...saved };
}

// Eingabe in den Wert des Feldes; undefined = ungültig.
export function parseField(f: Field, raw: string): unknown {
  if (f.kind === "choice") return f.options?.[Number(raw)]?.value;
  if (f.kind !== "number") return raw;
  const v = raw.trim() === "" ? NaN : Number(raw);
  if (!Number.isFinite(v) || (f.integer && !Number.isInteger(v)) || (f.min !== undefined && v < f.min) || (f.max !== undefined && v > f.max)) return undefined;
  return v;
}
