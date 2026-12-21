import assert from 'node:assert/strict';

function codes(schema, source) {
  assert.ok(Array.isArray(schema?.allOf), `Expected proxy_error schema with allOf in ${source}`);
  const parts = schema.allOf.filter((part) => part?.properties?.code);
  assert.equal(parts.length, 1, `Expected one proxy_error code enum in ${source}`);
  const values = parts[0].properties.code.enum;
  assert.ok(
    Array.isArray(values) && values.length > 0 && values.every((v) => typeof v === 'string'),
    `Invalid proxy_error code enum in ${source}`,
  );
  const unique = new Set(values);
  assert.equal(unique.size, values.length, `Duplicate proxy_error code in ${source}`);
  return unique;
}

const image = Bun.YAML.parse(await Bun.file(new URL('../openapi.yaml', import.meta.url)).text());
const api = await Bun.file(process.argv[2]).json();
const imageCodes = codes(
  image?.components?.schemas?.BrowserProxyErrorEventData,
  'server/openapi.yaml: BrowserProxyErrorEventData',
);
const apiCodes = codes(
  api?.components?.schemas?.BrowserProxyErrorEvent?.properties?.data,
  'published API: BrowserProxyErrorEvent.properties.data',
);

const apiOnly = [...apiCodes.difference(imageCodes)].sort();
const imageOnly = [...imageCodes.difference(apiCodes)].sort();
if (apiOnly.length || imageOnly.length) {
  console.error(`API-only: ${apiOnly.join(', ') || 'none'}`);
  console.error(`Image-only: ${imageOnly.join(', ') || 'none'}`);
  process.exitCode = 1;
}
