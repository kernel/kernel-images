import assert from 'node:assert/strict';

function codes(schema, source) {
  const parts = schema.allOf.filter((part) => part.properties?.code);
  assert.equal(parts.length, 1, `Expected one proxy_error code enum in ${source}`);
  const values = parts[0].properties.code.enum;
  assert.ok(
    Array.isArray(values) && values.length > 0 && values.every((v) => typeof v === 'string'),
    `Invalid proxy_error code enum in ${source}`,
  );
  return values.toSorted();
}

const image = Bun.YAML.parse(await Bun.file(new URL('../openapi.yaml', import.meta.url)).text());
const api = await Bun.file(process.argv[2]).json();
assert.deepEqual(
  codes(image.components.schemas.BrowserProxyErrorEventData, 'server/openapi.yaml'),
  codes(api.components.schemas.BrowserProxyErrorEvent.properties.data, 'published API'),
);
