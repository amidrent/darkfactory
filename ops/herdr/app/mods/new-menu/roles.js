// Pure declarative-role schema, matching and launch-argument helpers. This
// module must stay free of native, Herdr, Node and network imports.

const ROOT_KEYS = new Set(['schemaVersion', 'roles']);
const ROLE_KEYS = new Set([
  'id', 'label', 'tabName', 'spaces', 'machine', 'folder', 'prompt',
  'allowContinue', 'hibernateAfterMin', 'interactive', 'recovery',
]);

function invalid(field) {
  throw Object.assign(new Error(`invalid_roles:${field}`), { code: 'invalid_roles', field });
}

const text = value => typeof value === 'string' ? value.trim() : '';
const normalized = value => text(value).toLowerCase();
const hasControls = value => /[\u0000-\u001f\u007f]/.test(value);
const unsafeText = (value, max) => typeof value !== 'string' || !value.trim() ||
  value.length > max || hasControls(value) || value.includes('__DF_');

function validId(value) {
  return typeof value === 'string' && !value.includes('__DF_') &&
    /^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$/.test(value);
}

function validMachine(value) {
  return typeof value === 'string' && !value.includes('__DF_') &&
    /^[A-Za-z0-9](?:[A-Za-z0-9._-]{0,126}[A-Za-z0-9])?$/.test(value);
}

function validFolder(value) {
  if (typeof value !== 'string' || !value.startsWith('/') || value.includes('\0') ||
      value.includes('__DF_') || hasControls(value) || value.length > 4096 ||
      value.includes('//') || (value.length > 1 && value.endsWith('/'))) return false;
  return !value.split('/').some(part => part === '.' || part === '..');
}

// This module also runs in the desktop JS host with no Node imports.
export const ROLE_GUARD = 'After any context compaction, NEVER guess missing history, file contents, metrics or git SHAs. Re-read from disk or rerun verification. Report gaps if blocked.';
const guarded = prompt => prompt.includes(ROLE_GUARD) ? prompt : ROLE_GUARD + '\n' + prompt;

function validInteractive(role) {
  return role.interactive === 'lead-codex' && validId(role.id) && role.tabName === 'Lead' &&
    (role.recovery === undefined || role.recovery === 'osc7577') &&
    role.machine === 'cloud-worker' && role.allowContinue !== true && role.hibernateAfterMin === null &&
    validFolder(role.folder) && role.spaces?.length === 1;
}

function validTimeout(value) {
  return value === null || (Number.isSafeInteger(value) && value > 0);
}

export function validateRoles(registry) {
  if (!registry || typeof registry !== 'object' || Array.isArray(registry)) invalid('document');
  for (const key of Object.keys(registry)) if (!ROOT_KEYS.has(key)) invalid(`root.${key}`);
  if (registry.schemaVersion !== 1) invalid('schemaVersion');
  if (!Array.isArray(registry.roles)) invalid('roles');

  const ids = new Set();
  const routes = new Set();
  for (const [index, role] of registry.roles.entries()) {
    const at = `roles.${index}`;
    if (!role || typeof role !== 'object' || Array.isArray(role)) invalid(at);
    for (const key of Object.keys(role)) if (!ROLE_KEYS.has(key)) invalid(`${at}.${key}`);
    if (!validId(role.id)) invalid(`${at}.id`);
    if (ids.has(role.id)) invalid(`${at}.id.duplicate`);
    ids.add(role.id);
    if (unsafeText(role.label, 120)) invalid(`${at}.label`);
    if (unsafeText(role.tabName, 80)) invalid(`${at}.tabName`);
    if (!validMachine(role.machine)) invalid(`${at}.machine`);
    if (!Array.isArray(role.spaces) || role.spaces.length === 0) invalid(`${at}.spaces`);
    const seenSpaces = new Set();
    for (const space of role.spaces) {
      if (unsafeText(space, 120)) invalid(`${at}.spaces`);
      const key = normalized(space);
      if (seenSpaces.has(key)) invalid(`${at}.spaces.duplicate`);
      seenSpaces.add(key);
      const route = `${role.machine}\0${key}\0${normalized(role.tabName)}`;
      if (routes.has(route)) invalid(`${at}.tabName.conflict`);
      routes.add(route);
    }
    if (role.folder !== undefined && !validFolder(role.folder)) invalid(`${at}.folder`);
    if (typeof role.prompt !== 'string' || !role.prompt.trim() || role.prompt.length > 4000 ||
        role.prompt.includes('\0') || role.prompt.includes('__DF_')) invalid(`${at}.prompt`);
    if (role.allowContinue !== undefined && typeof role.allowContinue !== 'boolean') invalid(`${at}.allowContinue`);
    if ((role.interactive !== undefined || role.recovery !== undefined) && !validInteractive(role)) invalid(`${at}.interactive`);
    if (!validTimeout(role.hibernateAfterMin)) invalid(`${at}.hibernateAfterMin`);
    if (role.id === 'cto' && role.hibernateAfterMin !== null) invalid(`${at}.hibernateAfterMin.cto`);
  }
  return registry;
}

function validRegistry(registry) {
  try {
    validateRoles(registry);
    return true;
  } catch {
    return false;
  }
}

export function rolesForSpace(registry, space) {
  if (!validRegistry(registry)) return [];
  if (!space || typeof space !== 'object') return [];
  if (!text(space.id) || typeof space.machine !== 'string' || !space.machine) return [];
  const name = normalized(space.name);
  if (!name) return [];
  return registry.roles.filter(role =>
    role.machine === space.machine && role.spaces.some(candidate => normalized(candidate) === name));
}

function spaceIdentity(space) {
  return `${space?.machine ?? ''}\n${normalized(space?.name)}`;
}

export function roleTarget(registry, allSpaces, spaceId, roleId) {
  if (!Array.isArray(allSpaces)) return null;
  const matches = allSpaces.filter(space => space && space.id === spaceId);
  if (matches.length !== 1) return null;
  const space = matches[0];
  const duplicates = allSpaces.filter(candidate => candidate &&
    spaceIdentity(candidate) === spaceIdentity(space));
  if (duplicates.length !== 1) return null;
  const roles = rolesForSpace(registry, space).filter(role => role.id === roleId);
  if (roles.length !== 1) return null;
  return { space, role: roles[0] };
}


export function resumeArgv(harness, sessionId, agySkipPermissions = false) {
  if (typeof sessionId !== 'string' || !/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$/.test(sessionId)) return null;
  if (harness === 'agy') return agySkipPermissions === true
    ? ['agy', '--resume', sessionId, '--dangerously-skip-permissions']
    : ['agy', '--resume', sessionId];
  if (harness === 'codex') return ['codex', 'resume', sessionId];
  return null;
}

export function roleArgs(space, role, resume = false) {
  if (!space || !role || !text(space.id) || unsafeText(role.tabName, 80)) return null;
  if (resume && role.allowContinue !== true) return null;
  const folder = role.folder ?? space.folder;
  if (!validFolder(folder)) return null;
  if (!resume && (typeof role.prompt !== 'string' || !role.prompt.trim() || role.prompt.length > 4000 ||
      role.prompt.includes('\0') || role.prompt.includes('__DF_'))) return null;
  if (role.interactive !== undefined || role.recovery !== undefined) {
    const id = space.id.replace(/^cloud-worker\//, '');
    if (resume || !validInteractive(role) || space.machine !== role.machine || space.folder !== folder ||
        !/^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$/.test(id) || normalized(space.name) !== normalized(role.spaces[0])) return null;
    // The local worker re-reads the approved prompt and binds the actual PTY.
    return { space: space.id, name: role.tabName, folder,
      argv: ['__DF_WORKER_HOME__/.local/bin/df-herdr-interactive', role.id, id] };
  }
  return {
    space: space.id,
    name: role.tabName,
    folder,
    argv: resume
      ? ['agy', '-c', '--dangerously-skip-permissions']
      : ['agy', '--dangerously-skip-permissions', '-i', guarded(role.prompt)],
  };
}
