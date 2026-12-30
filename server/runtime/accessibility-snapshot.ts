import { inspect, type InspectOptions } from 'node:util';

export interface AXNode {
  nodeId: string;
  parentId?: string;
  childIds?: string[];
  ignored: boolean;
  backendDOMNodeId?: number;
  role?: { value: string };
  name?: { value: string };
  value?: { value: unknown };
  properties?: { name: string; value: { value: unknown } }[];
}

export interface AccessibilityNode {
  backendNodeId: number;
  role: string;
  name: string;
  value?: string;
  checked?: boolean | 'mixed';
  pressed?: boolean | 'mixed';
  selected?: boolean;
  expanded?: boolean;
  disabled?: boolean;
}

export interface AccessibilitySnapshot {
  url: string;
  title: string;
  nodes: AccessibilityNode[];
}

function accessibilityControlState(node: AXNode): Partial<AccessibilityNode> {
  const state: Partial<AccessibilityNode> = {};
  for (const property of node.properties ?? []) {
    const name = property.name;
    const observed = property.value?.value;
    if (name === 'checked' || name === 'pressed') {
      if (observed === 'mixed') state[name] = 'mixed';
      else if (observed === true || observed === 'true') state[name] = true;
      else if (observed === false || observed === 'false') state[name] = false;
    } else if (
      (name === 'selected' || name === 'expanded' || name === 'disabled') &&
      typeof observed === 'boolean'
    ) {
      state[name] = observed;
    }
  }
  return state;
}

const interactiveRoles = new Set([
  'link', 'button', 'textbox', 'checkbox', 'radio', 'combobox', 'listbox', 'option', 'menuitem',
  'menuitemcheckbox', 'menuitemradio', 'tab', 'switch', 'slider', 'searchbox', 'spinbutton',
  'treeitem', 'scrollbar', 'DisclosureTriangle', 'Iframe', 'IframePresentational',
]);
const feedbackRoles = new Set(['alert', 'alertdialog', 'status', 'log', 'marquee', 'timer', 'tooltip']);
const contextRoles = new Set([
  'banner', 'navigation', 'main', 'complementary', 'contentinfo', 'region', 'search', 'form',
  'tablist', 'menu', 'menubar', 'radiogroup', 'toolbar', 'tree', 'treegrid', 'grid', 'table', 'row', 'article',
]);

function interactiveNodes(byId: Map<string, AXNode>): Set<AXNode> {
  const keep = new Set<AXNode>();
  const withText = new Set<AXNode>();
  const focusLeaves = new Set<AXNode>();
  for (const node of byId.values()) {
    const role = node.role?.value ?? '';
    if (node.ignored || role === 'RootWebArea') continue;
    const props = node.properties ?? [];
    const live = props.some(p => p.name === 'live' && (p.value.value === 'polite' || p.value.value === 'assertive'));
    const focusable = props.some(p => p.name === 'focusable' && p.value.value === true);
    const editor = focusable && props.some(p => p.name === 'editable' && p.value.value);
    if (interactiveRoles.has(role) || feedbackRoles.has(role) || role === 'dialog' || role === 'heading' || live || editor) {
      keep.add(node);
      withText.add(node);
    } else if (focusable) {
      keep.add(node);
      if (!contextRoles.has(role)) focusLeaves.add(node);
    }
  }

  // Set iteration visits newly added nodes too, independent of CDP response order.
  const ancestors = new Set(keep);
  for (const node of ancestors) {
    const parent = node.parentId && byId.get(node.parentId);
    if (parent) {
      ancestors.add(parent);
      // A focus wrapper around other controls is not itself a reason to retain all page text.
      focusLeaves.delete(parent);
    }
    if (contextRoles.has(node.role?.value ?? '')) keep.add(node);
  }
  for (const node of focusLeaves) withText.add(node);
  for (const node of withText) {
    if (node.role?.value === 'StaticText') keep.add(node);
    for (const id of node.childIds ?? []) {
      const child = byId.get(id);
      if (child) withText.add(child);
    }
  }
  return keep;
}

function renderSnapshot(
  snapshot: AccessibilitySnapshot,
  duplicates: Set<AccessibilityNode>,
  opts: InspectOptions,
): string {
  const maxString = opts.maxStringLength ?? 8192;
  const quote = (s: string) => JSON.stringify(s.length > maxString ? s.slice(0, maxString) + '…' : s);
  const lines = [`${quote(snapshot.title)} ${quote(snapshot.url)}`];
  const limit = opts.maxArrayLength ?? 100;
  let omitted = 0;
  for (const node of snapshot.nodes) {
    if (duplicates.has(node)) continue;
    if (lines.length > limit) {
      omitted++;
      continue;
    }
    let line = `[${node.backendNodeId}] ${node.role}`;
    if (node.name) line += ` ${quote(node.name)}`;
    if (node.value !== undefined) line += ` value=${quote(node.value)}`;
    for (const key of ['checked', 'pressed', 'selected', 'expanded', 'disabled'] as const) {
      const state = node[key];
      if (state !== undefined) line += state === true ? ` ${key}` : ` ${key}=${state}`;
    }
    lines.push(line);
  }
  if (omitted) lines.push(`… ${omitted} more nodes`);
  return lines.join('\n');
}

export function buildAccessibilitySnapshot(
  nodes: AXNode[],
  url: string,
  title: string,
  interactive: boolean,
): AccessibilitySnapshot {
  const byId = new Map(nodes.map(node => [node.nodeId, node]));
  const keep = interactive ? interactiveNodes(byId) : undefined;
  const included = (node: AXNode) => !node.ignored && (!keep || keep.has(node));
  const snapshot: AccessibilitySnapshot = { url, title, nodes: [] };
  const duplicates = new Set<AccessibilityNode>();
  for (const node of nodes) {
    if (!node.backendDOMNodeId || !included(node)) continue;
    const projected: AccessibilityNode = {
      backendNodeId: node.backendDOMNodeId,
      role: String(node.role?.value ?? ''),
      name: String(node.name?.value ?? '').replace(/\s+/g, ' ').trim(),
      ...(node.value ? { value: String(node.value.value) } : {}),
      ...accessibilityControlState(node),
    };
    snapshot.nodes.push(projected);
    if (projected.role === 'StaticText' && node.parentId) {
      const parent = byId.get(node.parentId);
      if (parent?.backendDOMNodeId && included(parent) && parent.name?.value === node.name?.value) {
        duplicates.add(projected);
      }
    }
  }
  Object.defineProperty(snapshot, inspect.custom, {
    value: (_depth: number, opts: InspectOptions) => renderSnapshot(snapshot, duplicates, opts),
  });
  return snapshot;
}
