// Turns the Immich web app into a read-only one. Usage: node patch.mjs <immich checkout>
// Every edit must match, so a changed Immich version fails here instead of in the browser.
import { copyFileSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import path from 'node:path';

const src = path.join(process.argv[2], 'web', 'src');
const user = 'routes/(user)';
const tail = '[[photos=photos]]/[[assetId=id]]/+page.svelte';

const edit = (file, ...edits) => {
  const full = path.join(src, file);
  let text = readFileSync(full, 'utf8').replaceAll('\r\n', '\n');
  for (const [from, to] of edits) {
    const next = text.replaceAll(from, to);
    if (next === text) {
      throw new Error(`${file}: nothing matches ${from}`);
    }
    text = next;
  }
  writeFileSync(full, text);
};
const replace = (file, text) => {
  readFileSync(path.join(src, file)); // must exist
  writeFileSync(path.join(src, file), text);
};

writeFileSync(
  path.join(src, 'lib/utils/read-only.ts'),
  `// Added by Backup Viewer for Immich: only actions that change nothing stay available.
const allowed = new Set([
  'Cast', 'Copy', 'Download', 'DownloadOriginal', 'Info', 'KeyboardShortcuts', 'LockSession', 'PlayMotionPhoto', 'PlaySlideshow',
  'StopMotionPhoto', 'ViewInTimeline', 'ZoomIn', 'ZoomOut',
]);

export const readOnly = <T extends object>(actions: T): T =>
  Object.fromEntries(
    Object.entries(actions).map(([name, action]) => [name, allowed.has(name) ? action : { ...action, $if: () => false }]),
  ) as T;
`,
);

let wrapped = 0;
for (const name of readdirSync(path.join(src, 'lib/services'))) {
  if (!name.endsWith('.service.ts')) {
    continue;
  }
  const full = path.join(src, 'lib/services', name);
  const text = readFileSync(full, 'utf8').replaceAll('\r\n', '\n');
  const next = text.replaceAll(/\n  return (\{[\sA-Za-z,]+\});/g, (_, list) => (wrapped++, `\n  return readOnly(${list});`));
  if (next !== text) {
    writeFileSync(full, `import { readOnly } from '#lib/utils/read-only.ts';\n${next}`);
  }
}
if (wrapped < 20) {
  throw new Error(`only ${wrapped} action lists found`);
}

// nobody "owns" a photo for editing purposes
for (const file of ['DetailPanel', 'DetailPanelDate', 'AssetViewerNavBar']) {
  edit(`lib/components/asset-viewer/${file}.svelte`, [/(isOwner = \$derived)\(authManager\.authenticated && [^\n]+\);/g, '$1(false);']);
}
edit('lib/components/asset-viewer/DetailPanel.svelte', [/\{#if isOwner\}(\s*<IconButton\s*icon=\{mdiInformationOutline\})/g, '{#if true}$1']);
edit(
  'lib/components/asset-viewer/DetailPanelTags.svelte',
  ['{#if isOwner && !authManager.isSharedLink}', '{#if tags.length > 0}'],
  [/<Badge\s*onClose=\{\(\) => handleRemove\(tag\.id\)\}/g, '<Badge'],
);
edit('lib/managers/asset-multi-select-manager.svelte.ts', [/isAllUserOwned = \$derived\([\s\S]*?\n  \);/g, 'isAllUserOwned = $derived(false);']);
edit('lib/services/album.service.ts', [/(isAlbumEditor = \(album: AlbumResponseDto\)) =>[\s\S]*?;/g, '$1 => album.albumUsers.length < 0;']);

const nothing = '<script lang="ts">\n  // removed in the read-only viewer\n  const _: Record<string, unknown> = $props();\n</script>\n';
for (const file of [
  'lib/components/timeline/actions/DeleteAssetsAction.svelte',
  'lib/components/timeline/actions/SetVisibilityAction.svelte',
  'lib/components/timeline/actions/LinkLivePhotoAction.svelte',
  `${user}/DragAndDropUploadOverlay.svelte`,
]) {
  replace(file, nothing);
}
edit('lib/components/timeline/actions/TimelineKeyboardActions.svelte', [
  /\n\s*\{ shortcut: \{ key: '(Delete|s|f)'[^\n]*\},(?=\n)/g,
  '',
]);

// sidebar and top bar
edit(
  'lib/components/shared-components/side-bar/UserSidebar.svelte',
  [/\n  <NavbarItem\n    title=\{\$t\('sharing'\)\}[\s\S]*?\/>/g, ''],
  [/\n  <NavbarItem title=\{\$t\('utilities'\)\}[^\n]*/g, '\n  <div data-sveltekit-reload><NavbarItem title="Duplikaty" href="/_viewer/duplicates" icon={mdiContentDuplicate} /><NavbarItem title="Zmiana właściciela" href="/_viewer/owner" icon={mdiAccountSwitchOutline} /><NavbarItem title="Kopia zapasowa" href="/_viewer/clone" icon={mdiContentSaveOutline} /></div>'],
  ['    mdiFolderOutline,\n', '    mdiAccountSwitchOutline,\n    mdiContentDuplicate,\n    mdiContentSaveOutline,\n    mdiFolderOutline,\n'],
  [/(\n  )(<NavbarItem title=\{\$t\('locked_folder'\)\}[^\n]*)/g, '$1{#if auth.data?.pinCode}$1  $2$1{/if}'],
  ["import { getUserConfigQuery }", "import { getAuthStatusQuery } from '#lib/queries/auth.query.ts';\n  import { getUserConfigQuery }"],
  ['import { createPreloadedQuery }', 'import { createPreloadedQuery, createQuery }'],
  ['  const query = createPreloadedQuery', '  const auth = createQuery(getAuthStatusQuery);\n  const query = createPreloadedQuery'],
);
replace(
  'lib/components/shared-components/side-bar/BottomInfo.svelte',
  `<script lang="ts">
  import { onMount } from 'svelte';

  let dumpName = $state('');

  onMount(async () => {
    const response = await fetch('/_viewer/status');
    ({ dumpName } = await response.json());
  });
</script>

<div class="ms-4 mt-auto mb-6 pt-6 text-xs wrap-anywhere text-gray-500 dark:text-gray-400">
  <p class="font-medium">Podgląd backupu, tylko do odczytu</p>
  <p class="mt-1">{dumpName}</p>
  <a href="/_viewer/licenses" target="_blank" class="mt-1 inline-block underline">Licencje i kod źródłowy</a>
</div>
`,
);
edit('lib/components/layouts/UserPageLayout.svelte', ['<NavigationBar onUploadClick={() => openFileUploadDialog()} />', '<NavigationBar />']);
edit(
  'lib/components/shared-components/navigation-bar/NavigationBar.svelte',
  [/\n        <div\n          \{@attach clickOutside\(\{\n            onOutclick: \(\) => \(shouldShowNotificationPanel[\s\S]*?\{\/if\}\n        <\/div>(?=\n)/g, ''],
);
replace(
  'lib/components/shared-components/navigation-bar/AccountInfoPanel.svelte',
  `<script lang="ts">
  import { focusTrap } from '#lib/actions/focus-trap.ts';
  import { authManager } from '#lib/managers/auth-manager.svelte.ts';
  import { fade } from 'svelte/transition';
  import UserAvatar from '../UserAvatar.svelte';

  type Props = { onClose?: () => void };
  const { onClose: _onClose }: Props = $props();
</script>

<div
  in:fade={{ duration: 100 }}
  out:fade={{ duration: 100 }}
  id="account-info-panel"
  class="absolute inset-e-6 top-19 z-1 flex w-[min(320px,100vw-50px)] flex-col items-center gap-4 rounded-3xl border bg-light p-6 shadow-lg"
  {@attach focusTrap()}
>
  <UserAvatar user={authManager.user} size="xl" />
  <div class="text-center">
    <p class="text-lg font-medium text-primary">{authManager.user.name}</p>
    <p class="text-sm text-gray-500 dark:text-immich-dark-fg">{authManager.user.email}</p>
  </div>
  <a href="/_viewer/users" data-sveltekit-reload class="rounded-full border px-4 py-2 text-sm hover:bg-subtle">
    Zmień użytkownika
  </a>
</div>
`,
);
edit('lib/stores/websocket.ts', [/(openWebsocketConnection = \(\) => )\{\n  try \{[\s\S]*?\n  \}\n\};/g, '$1{};']);

// pages
edit(`${user}/albums/AlbumsControls.svelte`, [/\n<!-- Create Album -->\n<Button[\s\S]*?<\/Button>\n/g, '\n']);
edit(`${user}/albums/+page.svelte`, [' onClick={() => createAlbumAndRedirect()}', '']);
for (const page of [`${user}/photos/[[assetId=id]]/+page.svelte`, `${user}/recently-added/${tail}`]) {
  edit(page, [' onClick={() => openFileUploadDialog()}', '']);
}
edit(
  `${user}/albums/[albumId=id]/${tail}`,
  [/\{#if album\.assetCount === 0\}(\s*<section id="empty-album")/g, '{#if false}$1'],
  ['onclick={(event) => Actions.Options.onAction({ event, action: Actions.Options })}', 'disabled'],
  ['{#if isOwned || album.albumUsers.length > 1}', '{#if containsEditors}'],
  ['{#if isOwned && album.assetCount > 0}', '{#if false}'],
  ['{#if assetMultiSelectManager.assets.length === 1}', '{#if false}'],
);
edit(
  `${user}/people/+page.svelte`,
  [/\n\s*<Button leadingIcon=\{mdiEyeOutline\}[\s\S]*?<\/Button>/g, ''],
  [/<input\n\s*type="text"\n[\s\S]*?\/>/g, '<p class="mt-2 min-h-6 truncate text-center text-sm font-medium text-primary">{person.name}</p>'],
);
edit(`${user}/people/PeopleCard.svelte`, [/\n    <div class="absolute inset-e-2 top-2 [\s\S]*?\n    <\/div>/g, '']);
edit(
  `${user}/people/[personId]/${tail}`,
  [/<button type="button" title=\{\$t\('edit_name'\)\} onclick=\{\(\) => \(isEditingName = true\)\}>([\s\S]*?)<\/button>\s*<IconButton\s*icon=\{mdiPencilOutline\}[\s\S]*?\/>/g, '<div>$1</div>'],
  ["person.name || $t('add_a_name')", "person.name || $t('no_name')"],
  [/actions=\{personActionsEnabled \? \[[^\n]*\] : \[\]\}/g, 'actions={[]}'],
  [/\n\s*<ContextMenuButton\n\s*items=\{\[SelectFeaturePhoto[\s\S]*?\/>/g, ''],
  [/\n\s*<MenuOption\n\s*icon=\{mdiAccountMultipleCheckOutline\}[\s\S]*?\/>/g, ''],
);
// the server program reads the fifth part, so the list beside the map shows the same photos as the map
edit(`${user}/map/[[photos=photos]]/[[assetId=id]]/MapTimelinePanel.svelte`, [
  '${ceil(bbox.north, 6)}`',
  "${ceil(bbox.north, 6)}${$mapSettings.withSharedAlbums ? ',shared' : ''}`",
]);
edit(`${user}/trash/${tail}`, [/\n\s*<RestoreAction [^\n]*\/>/g, ''], [/\n      <p class="p-4 font-medium[\s\S]*?<\/p>/g, '']);
edit(`${user}/memories/[id]/${tail.replace('+page', 'MemoryViewer')}`, [
  /<div class="flex items-center">\s*<IconButton\s*icon=\{current\.memory\.isSaved[\s\S]*?<\/ButtonContextMenu>\s*<\/div>/g,
  '<div></div>',
]);

// FUTO Backups: the viewer cannot use it, and its licence (Source First) does not fit into an AGPL program
const futo = '@futo-org/';
rmSync(path.join(src, 'routes/admin/backups'), { recursive: true });
rmSync(path.join(src, 'routes/maintenance/MaintenanceRestoreFlow.svelte'));
replace('routes/maintenance/+page.svelte', nothing);
edit(
  'lib/components/layouts/AdminPageLayout.svelte',
  [/\n  import \{ ImmichBackupsAdminNavButton \}[^\n]*/g, ''],
  [/\n\s*<ImmichBackupsAdminNavButton [^\n]*/g, ''],
);
edit(
  'lib/managers/language-manager.svelte.ts',
  [/\nimport \{ setYuccaLanguage \}[^\n]*/g, ''],
  [/\n    await setYuccaLanguage\([^\n]*/g, ''],
  ['import { convertBCP47, langs }', 'import { langs }'],
);
edit(
  'routes/+layout.ts',
  [/\nimport \{ configureYucca \}[^\n]*/g, ''],
  [/\n  configureYucca\([^\n]*/g, ''],
);
for (const name of readdirSync(src, { recursive: true })) {
  if (/\.(ts|js|svelte|css)$/.test(name) && readFileSync(path.join(src, name), 'utf8').includes(futo)) {
    throw new Error(`${name} still uses ${futo}`);
  }
}

// own name and icon: Immich's are trademarks that its licence does not cover
const appName = 'Backup Viewer for Immich';
const brand = path.join(import.meta.dirname, 'brand');
const icons = ['icon.svg', 'favicon.ico', 'apple-icon-180.png', 'manifest-icon-192.maskable.png', 'manifest-icon-512.maskable.png'];
for (const name of icons) {
  readFileSync(path.join(src, '../static', name)); // must exist
  copyFileSync(path.join(brand, name), path.join(src, '../static', name));
}
for (const name of ['icon', 'inline-light', 'inline-dark']) {
  copyFileSync(path.join(brand, `${name}.svg`), path.join(src, `viewer-${name}.svg`));
}
rmSync(path.join(src, '../static/feature-panel.png'), { force: true });
edit('../static/manifest.json', [/"(name|short_name)": "Immich"/g, `"$1": "${appName}"`], [/"description": "[^"]*"/g, '"description": "Read-only viewer for Immich backups"']);
edit('routes/+layout.svelte', ["|| 'Web'} - Immich</title>", `|| 'Backup'} - ${appName}</title>`]);
edit('routes/+layout.ts', ["title: 'Immich'", "title: 'Backup'"]);
edit(
  'app.html',
  [/<svg [\s\S]*?<\/svg>/g, readFileSync(path.join(brand, 'icon.svg'), 'utf8').trim()],
  [/,\s*loadspin 8s linear infinite/g, ''],
);
edit(
  '../vite.config.ts',
  ['const notFoundGetLine', `// Added by ${appName}: every logo of @immich/ui is replaced with the viewer's own
const ownLogos = (): Plugin => ({
  name: 'viewer:logos',
  enforce: 'pre',
  resolveId(source) {
    const [, kind] = /\\/immich-logo(-[a-z-]+)?\\.svg$/.exec(source) ?? [];
    if (/\\/immich-logo[^/]*\\.svg$/.test(source)) {
      const file = !kind ? 'icon' : kind.endsWith('dark') ? 'inline-dark' : 'inline-light';
      return path.join(import.meta.dirname, \`src/viewer-\${file}.svg\`);
    }
  },
});

const notFoundGetLine`],
  ['  plugins: [\n', '  plugins: [\n    ownLogos(),\n'],
);
console.log(`patched ${src} (${wrapped} action lists)`);
