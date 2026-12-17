import { assertEquals } from "jsr:@std/assert";
import { formData, formFields, parseField } from "./graphics-logic.ts";

const schema = {
  properties: {
    name: { type: "string", title: "Name", default: "Anna" },
    color: { type: "string", gddType: "color-rrggbb", default: "#ff0000" },
    text: { type: "string", gddType: "multi-line" },
    side: { type: "string", enum: ["l", "r"], gddOptions: { labels: { l: "links" } }, default: "l" },
    size: { type: "integer", minimum: 1, maximum: 9, default: 3 },
    on: { type: "boolean", default: true },
    rows: { type: "array", default: [1] },
  },
};

Deno.test("Formularfelder aus dem Schema; verschachtelte Felder behalten nur die Vorgabe", () => {
  const f = formFields(schema);
  assertEquals(f.map((x) => `${x.key}:${x.kind}`), ["name:text", "color:color", "text:lines", "side:choice", "size:number", "on:bool"]);
  assertEquals(f[0].label, "Name");
  assertEquals(f[3].options?.map((o) => o.label), ["links", "r"]);
  assertEquals(formFields(undefined), []);
  assertEquals(formData(schema, { name: "Ben", extra: 1 }), { name: "Ben", color: "#ff0000", side: "l", size: 3, on: true, rows: [1], extra: 1 });
});

Deno.test("Eingaben werden geprüft", () => {
  const f = Object.fromEntries(formFields(schema).map((x) => [x.key, x]));
  assertEquals(parseField(f.size, "4"), 4);
  for (const bad of ["", "x", "1.5", "0", "10"]) assertEquals(parseField(f.size, bad), undefined);
  assertEquals(parseField(f.side, "1"), "r");
  assertEquals(parseField(f.name, ""), "");
});
