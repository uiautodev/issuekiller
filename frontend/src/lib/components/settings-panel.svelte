<script lang="ts">
	import X from '@lucide/svelte/icons/x';
	import { onDestroy, onMount, tick } from 'svelte';
	import {
		getAuth,
		getConfig,
		getDetect,
		getUpdate,
		openExternal,
		pollDevice,
		postRestart,
		postToken,
		postUpdate,
		putConfig,
		startDevice
	} from '#lib/api.ts';
	import { dashboard } from '#lib/dashboard.svelte.ts';
	import { showModalDialog } from '#lib/dialog.ts';
	import { t } from '#lib/i18n.svelte.ts';
	import { FALLBACK_AGENTS } from '#lib/project-config.ts';
	import {
		DEFAULT_IMPLEMENT_PARALLEL,
		PARALLEL_MAX,
		PARALLEL_MIN,
		parallelOrDefault,
		parseParallel
	} from '#lib/parallel.ts';
	import {
		DEFAULT_MAX_FIX_ROUNDS,
		DEFAULT_SELF_REVIEW_ROUNDS,
		parseRounds,
		ROUNDS_MAX,
		ROUNDS_MIN,
		roundsOrDefault
	} from '#lib/rounds.ts';
	import type {
		AuthPayload,
		ConfigPayload,
		DetectPayload,
		DevicePayload,
		UpdatePayload
	} from '#lib/types.ts';
	import { cn } from '#lib/utils.ts';
	import Button from '#lib/components/ui/button.svelte';
	import Input from '#lib/components/ui/input.svelte';
	import Select from '#lib/components/ui/select.svelte';

	interface Feedback {
		text: string;
		kind: 'idle' | 'ok' | 'fail';
	}

	// The dialog is a tab interface, not one scrolling page: only the selected
	// section is visible, and the vertical nav plus the horizontal row on narrow
	// screens are one tablist driving the same `tab` value. Selection follows
	// focus, as for native tabs.
	const TABS = [
		{ id: 'auth', label: 'settings.navAuth' },
		{ id: 'config', label: 'settings.navConfig' },
		{ id: 'update', label: 'settings.navUpdate' }
	] as const;

	type TabID = (typeof TABS)[number]['id'];

	let tab = $state<TabID>('config');
	let tabInitialised = $state(false);

	let configDoc = $state<Record<string, unknown>>({});
	let configDefaults = $state<Record<string, unknown>>({});
	let configPath = $state('–');
	let configVersion = $state('–');
	let configProblem = $state('');

	let form = $state({ agent: 'opencode', model: '', proxy: '', webPort: '0', updateProxy: '', selfUpdate: false, followMaster: false, maxFixRounds: String(DEFAULT_MAX_FIX_ROUNDS), selfReviewRounds: String(DEFAULT_SELF_REVIEW_ROUNDS), implementParallel: String(DEFAULT_IMPLEMENT_PARALLEL) });

	let agents = $state<{ id: string; name?: string; version?: string }[]>([]);
	let models = $state<string[]>([]);
	let detected = $state<DetectPayload | null>(null);

	let feedback = $state<Feedback>({ text: '', kind: 'idle' });
	let busy = $state('');

	let auth = $state<AuthPayload | null>(null);
	let authFeedback = $state<Feedback>({ text: '', kind: 'idle' });
	let authBusy = $state(false);
	let authDevice = $state<DevicePayload | null>(null);
	let authToken = $state('');
	let authTimer: ReturnType<typeof setTimeout> | null = null;

	let update = $state<UpdatePayload | null>(null);
	let updateStatus = $state('');

	let dialog = $state<HTMLDialogElement | null>(null);

	$effect(() => {
		if (!dialog) return;
		return showModalDialog(dialog);
	});

	function close(): void {
		dialog?.close();
	}

	function selectTab(id: TabID): void {
		tab = id;
		// The roving tabindex moves with the selection, so focus the new tab
		// after the DOM update; keyboard and pointer both end up consistent.
		void tick().then(() => document.getElementById('settings-tab-' + id)?.focus());
	}

	function onTabKeydown(event: KeyboardEvent): void {
		const index = TABS.findIndex((section) => section.id === tab);
		let next = index;
		if (event.key === 'ArrowRight' || event.key === 'ArrowDown') next = (index + 1) % TABS.length;
		else if (event.key === 'ArrowLeft' || event.key === 'ArrowUp')
			next = (index - 1 + TABS.length) % TABS.length;
		else if (event.key === 'Home') next = 0;
		else if (event.key === 'End') next = TABS.length - 1;
		else return;
		event.preventDefault();
		selectTab(TABS[next].id);
	}

	let agentOptions = $derived.by<{ id: string; version?: string }[]>(() =>
		agents.length ? agents : FALLBACK_AGENTS
	);
	let agentSelectOptions = $derived.by(() => {
		const options = agentOptions.map((agent) => ({
			value: agent.id,
			label: agent.version ? agent.id + ' · ' + agent.version : agent.id
		}));
		// A config may name an agent that is not installed here; keep it
		// selectable instead of silently switching the saved value.
		if (form.agent && !agentOptions.some((agent) => agent.id === form.agent)) {
			options.push({ value: form.agent, label: form.agent });
		}
		return options;
	});

	function pick(doc: Record<string, unknown>, key: string, fallback: unknown): unknown {
		if (doc[key] !== undefined) return doc[key];
		if (configDefaults[key] !== undefined) return configDefaults[key];
		return fallback;
	}

	function setFeedback(message: string, kind: Feedback['kind'] = 'idle'): void {
		feedback = { text: message, kind };
	}

	function formError(message: string): void {
		setFeedback(t('settings.failed', { msg: message }), 'fail');
	}

	function applyConfigPayload(data: ConfigPayload): void {
		configDoc = data.config || {};
		configDefaults = data.defaults || {};
		configPath = data.path + (data.exists ? '' : ' · ' + t('settings.newFile'));
		configVersion = data.version || '–';
		configProblem = data.configError || data.error || '';
		// Open on the login tab while there is no usable config; everything
		// else starts on the config tab. A manual reload keeps the open tab.
		if (!tabInitialised) {
			tab = configProblem ? 'auth' : 'config';
			tabInitialised = true;
		}
		const agent = String(pick(configDoc, 'codingAgent', 'opencode'));
		form.agent = agent;
		form.model = String(pick(configDoc, 'model', ''));
		form.proxy = String(pick(configDoc, 'proxy', ''));
		const port = configDoc.webPort !== undefined ? configDoc.webPort : 0;
		form.webPort = String(port);
		form.updateProxy = String(pick(configDoc, 'updateProxy', ''));
		form.selfUpdate = Boolean(pick(configDoc, 'selfUpdate', false));
		form.followMaster = Boolean(pick(configDoc, 'followMaster', false));
		form.maxFixRounds = String(
			roundsOrDefault(pick(configDoc, 'maxFixRounds', DEFAULT_MAX_FIX_ROUNDS), DEFAULT_MAX_FIX_ROUNDS)
		);
		form.selfReviewRounds = String(
			roundsOrDefault(
				pick(configDoc, 'selfReviewRounds', DEFAULT_SELF_REVIEW_ROUNDS),
				DEFAULT_SELF_REVIEW_ROUNDS
			)
		);
		form.implementParallel = String(
			parallelOrDefault(
				pick(configDoc, 'implementParallel', DEFAULT_IMPLEMENT_PARALLEL),
				DEFAULT_IMPLEMENT_PARALLEL
			)
		);
		models = [];
		detected = null;
		update = null;
		updateStatus = '';
	}

	async function loadConfig(): Promise<void> {
		try {
			applyConfigPayload(await getConfig());
		} catch (err) {
			formError(err instanceof Error ? err.message : String(err));
		}
	}

	// The panel owns the global keys only: per-repo overrides are edited in the
	// project dialog, so the document's `repos` is passed through untouched.
	async function saveSettings(event: SubmitEvent): Promise<void> {
		event.preventDefault();
		const doc = JSON.parse(JSON.stringify(configDoc || {})) as Record<string, unknown>;
		const assign = (key: string, value: unknown) => {
			if (value === '' || value === null || value === undefined) delete doc[key];
			else doc[key] = value;
		};
		assign('codingAgent', form.agent);
		assign('model', form.model.trim());
		assign('proxy', form.proxy.trim());
		assign('updateProxy', form.updateProxy.trim());
		const port = Number(form.webPort);
		doc.webPort = Number.isFinite(port) && port >= 0 && port <= 65535 ? Math.trunc(port) : 0;
		doc.selfUpdate = form.selfUpdate;
		doc.followMaster = form.followMaster;
		// The form is novalidate: native constraints would block submit before
		// this handler and show a browser bubble, so both bounds are checked
		// here and the first bad field is focused with the translated message.
		const maxFixRounds = parseRounds(form.maxFixRounds);
		if (maxFixRounds === null) {
			document.getElementById('settings-max-fix-rounds')?.focus();
			setFeedback(t('settings.roundsInvalid'), 'fail');
			return;
		}
		const selfReviewRounds = parseRounds(form.selfReviewRounds);
		if (selfReviewRounds === null) {
			document.getElementById('settings-self-review-rounds')?.focus();
			setFeedback(t('settings.roundsInvalid'), 'fail');
			return;
		}
		const implementParallel = parseParallel(form.implementParallel);
		if (implementParallel === null) {
			document.getElementById('settings-implement-parallel')?.focus();
			setFeedback(t('settings.parallelInvalid'), 'fail');
			return;
		}
		// Keep a sparse config sparse: the wizard omits defaults, so only a
		// non-default count is written.
		if (maxFixRounds === DEFAULT_MAX_FIX_ROUNDS) delete doc.maxFixRounds;
		else doc.maxFixRounds = maxFixRounds;
		if (selfReviewRounds === DEFAULT_SELF_REVIEW_ROUNDS) delete doc.selfReviewRounds;
		else doc.selfReviewRounds = selfReviewRounds;
		if (implementParallel === DEFAULT_IMPLEMENT_PARALLEL) delete doc.implementParallel;
		else doc.implementParallel = implementParallel;

		busy = 'save';
		setFeedback(t('settings.saving'));
		try {
			await putConfig(doc);
			configDoc = doc;
			setFeedback(t('settings.saved'), 'ok');
			if (dashboard.data?.configError) setTimeout(() => dashboard.closeSettings(), 1200);
			setTimeout(() => dashboard.refreshState(), 1500);
		} catch (err) {
			formError(err instanceof Error ? err.message : String(err));
		} finally {
			busy = '';
		}
	}

	async function runDetect(): Promise<void> {
		busy = 'detect';
		setFeedback(t('settings.detecting'));
		try {
			// The repo probe reads the watched list from the config file, so the
			// panel only asks for the selected agent, the models and the proxy.
			const params = new URLSearchParams({ agent: form.agent || '', proxy: '1' });
			const data = (await getDetect(params)) as DetectPayload;
			agents = data.agents || [];
			models = data.models || [];
			detected = data;
			setFeedback(t('settings.detected'), 'ok');
		} catch (err) {
			formError(err instanceof Error ? err.message : String(err));
		} finally {
			busy = '';
		}
	}

	async function restartEngine(): Promise<void> {
		busy = 'restart';
		setFeedback(t('settings.restarting'));
		try {
			await postRestart();
			setFeedback(t('settings.restarting'), 'ok');
		} catch (err) {
			formError(err instanceof Error ? err.message : String(err));
		} finally {
			busy = '';
		}
	}

	async function checkUpdate(): Promise<void> {
		busy = 'check-update';
		updateStatus = t('settings.updateChecking');
		try {
			update = (await getUpdate()) as UpdatePayload;
			if (update.error) {
				updateStatus = t('settings.updateFailed', { msg: update.error });
			} else {
				updateStatus = update.available
					? t('settings.updateAvailable', { latest: update.latest })
					: t('settings.updateCurrent', { current: update.current });
			}
		} catch (err) {
			updateStatus = t('settings.updateFailed', {
				msg: err instanceof Error ? err.message : String(err)
			});
		} finally {
			busy = '';
		}
	}

	async function installUpdate(): Promise<void> {
		busy = 'install-update';
		updateStatus = t('settings.updateInstalling');
		try {
			const data = (await postUpdate()) as UpdatePayload;
			updateStatus = t('settings.updateInstalled', { latest: data.latest });
		} catch (err) {
			updateStatus = t('settings.updateFailed', {
				msg: err instanceof Error ? err.message : String(err)
			});
		} finally {
			busy = '';
		}
	}

	function authHint(data: AuthPayload | null): string {
		if (!data?.authenticated) return t('auth.hint');
		return t(data.refreshable ? 'auth.hintRefresh' : 'auth.hintBot');
	}

	function applyAuth(data: AuthPayload): void {
		auth = data;
		if (data.pending && data.device) openAuthDevice(data.device);
	}

	function openAuthDevice(device: DevicePayload | null): void {
		authDevice = device;
		if (authTimer) {
			clearTimeout(authTimer);
			authTimer = null;
		}
		if (!device) return;
		authFeedback = { text: t('auth.waiting'), kind: 'idle' };
		const delay = Math.max(2, Math.min(10, device.interval || 5)) * 1000;
		authTimer = setTimeout(pollAuth, delay);
	}

	async function pollAuth(): Promise<void> {
		authTimer = null;
		try {
			const data = (await pollDevice()) as AuthPayload;
			if (data.pending) {
				openAuthDevice(data.device || null);
				return;
			}
			authDevice = null;
			authFeedback = {
				text: t('auth.success', { login: data.login ? '@' + data.login : '' }),
				kind: 'ok'
			};
			auth = data;
		} catch (err) {
			authDevice = null;
			authFeedback = {
				text: t('auth.failed', { msg: err instanceof Error ? err.message : String(err) }),
				kind: 'fail'
			};
		}
	}

	async function login(): Promise<void> {
		authBusy = true;
		authFeedback = { text: t('auth.starting'), kind: 'idle' };
		try {
			applyAuth((await startDevice()) as AuthPayload);
		} catch (err) {
			authFeedback = {
				text: t('auth.failed', { msg: err instanceof Error ? err.message : String(err) }),
				kind: 'fail'
			};
		} finally {
			authBusy = false;
		}
	}

	async function pasteToken(): Promise<void> {
		const token = authToken.trim();
		if (!token) {
			authFeedback = { text: t('auth.failed', { msg: 'token is required' }), kind: 'fail' };
			return;
		}
		authBusy = true;
		authFeedback = { text: t('auth.pasting'), kind: 'idle' };
		try {
			const data = await postToken(token);
			authToken = '';
			authFeedback = {
				text: t('auth.pasted', { login: data.login ? '@' + data.login : '' }),
				kind: 'ok'
			};
			auth = { authenticated: true, login: data.login, source: 'token', refreshable: false };
		} catch (err) {
			authFeedback = {
				text: t('auth.pasteFailed', { msg: err instanceof Error ? err.message : String(err) }),
				kind: 'fail'
			};
		} finally {
			authBusy = false;
		}
	}

	async function loadAuth(): Promise<void> {
		try {
			applyAuth((await getAuth()) as AuthPayload);
		} catch (err) {
			authFeedback = {
				text: t('auth.failed', { msg: err instanceof Error ? err.message : String(err) }),
				kind: 'fail'
			};
		}
	}

	onMount(() => {
		void loadConfig();
		void loadAuth();
	});

	onDestroy(() => {
		if (authTimer) clearTimeout(authTimer);
	});
</script>

<dialog
	bind:this={dialog}
	class="settings-dialog"
	closedby="any"
	aria-labelledby="settings-title"
	data-testid="settings"
	onclose={() => dashboard.closeSettings()}
>
	<div class="flex h-full min-h-0 flex-col">
		<header class="flex items-start gap-3 border-b px-5 py-4">
			<div class="min-w-0">
				<h2 id="settings-title" class="font-sans text-xl font-semibold">{t('settings.title')}</h2>
				<div class="mt-1 text-xs break-words text-muted-foreground" data-testid="settings-path">
					{configPath}
				</div>
			</div>
			<Button
				variant="ghost"
				size="icon"
				class="ml-auto flex-none"
				aria-label={t('settings.close')}
				autofocus
				onclick={close}
			>
				<X class="size-4" />
			</Button>
		</header>

		<div class="flex min-h-0 flex-1 flex-col md:flex-row">
			<!-- One tablist drives both layouts: a vertical column from md up, a
			     horizontal scrolling row below it. No focusgroup dependency:
			     roving tabindex plus the arrow keys works in every engine,
			     including the desktop shell's WKWebView. -->
			<div
				class="flex flex-none gap-1 overflow-x-auto border-b p-3 md:w-40 md:flex-col md:overflow-visible md:border-r md:border-b-0"
				role="tablist"
				aria-label={t('settings.aria')}
				data-testid="settings-tabs"
			>
				{#each TABS as section (section.id)}
					<button
						type="button"
						role="tab"
						id={'settings-tab-' + section.id}
						aria-selected={tab === section.id}
						tabindex={tab === section.id ? 0 : -1}
						class={cn(
							'rounded-md px-3 py-2 text-left text-sm whitespace-nowrap text-muted-foreground transition-colors hover:bg-accent hover:text-foreground',
							tab === section.id && 'bg-accent text-foreground'
						)}
						onclick={() => selectTab(section.id)}
						onkeydown={onTabKeydown}
					>
						{t(section.label)}
					</button>
				{/each}
			</div>

			<div class="min-h-0 flex-1 overflow-auto px-5 py-4">
				<!-- login -->
				<div
					id="settings-auth"
					role="tabpanel"
					aria-labelledby="settings-tab-auth"
					hidden={tab !== 'auth'}
					class="flex flex-col gap-2.5 rounded-lg border border-phase-work/30 bg-phase-work/5 p-4"
					data-testid="auth-panel"
				>
					<div class="flex flex-wrap items-baseline gap-2.5">
						<span class="text-base tracking-[0.04em]">{t('auth.title')}</span>
						<span
							class={cn(
								'text-sm',
								auth?.authenticated ? 'text-phase-done' : auth ? 'text-phase-blocked' : 'text-muted-foreground'
							)}
							data-testid="auth-state"
						>
							{auth
								? auth.authenticated
									? auth.login
										? t('auth.loggedInAs', { login: '@' + auth.login })
										: t('auth.loggedIn')
									: t('auth.loggedOut')
								: '–'}
						</span>
					</div>
					<p class="m-0 text-sm leading-normal text-muted-foreground">{authHint(auth)}</p>
					{#if authDevice}
						<div class="flex flex-wrap items-center gap-3.5 rounded-md border bg-background px-2.5 py-2" data-testid="auth-device">
							<span class="text-2xs tracking-[0.06em] text-muted-foreground">{t('auth.code')}</span>
							<code class="text-lg font-semibold tracking-[0.16em] text-phase-wait">{authDevice.userCode || '----'}</code>
							<Button
								variant="outline"
								onclick={() => openExternal(authDevice?.verificationUri || '')}
							>
								{t('auth.open')}
							</Button>
						</div>
					{/if}
					<div class="flex flex-wrap items-center gap-2">
						<Button variant="outline" disabled={authBusy} onclick={login}>
							{auth?.authenticated ? t('auth.relogin') : t('auth.login')}
						</Button>
						<span
							class={cn(
								'text-xs text-muted-foreground',
								authFeedback.kind === 'ok' && 'text-phase-done',
								authFeedback.kind === 'fail' && 'text-phase-blocked'
							)}
							role="status"
						>
							{authFeedback.text}
						</span>
					</div>
					<details>
						<summary class="cursor-pointer text-sm text-muted-foreground">{t('auth.pasteToggle')}</summary>
						<div class="mt-2 flex flex-wrap items-end gap-2">
							<label class="flex min-w-[150px] flex-1 flex-col gap-1">
								<span class="text-xs tracking-[0.04em] text-muted-foreground">{t('auth.pasteLabel')}</span>
								<Input
									type="password"
									spellcheck="false"
									autocomplete="off"
									placeholder={t('auth.pastePlaceholder')}
									bind:value={authToken}
								/>
							</label>
							<Button variant="outline" disabled={authBusy} onclick={pasteToken}>
								{t('auth.pasteSave')}
							</Button>
						</div>
					</details>
				</div>

				<div
					id="settings-config"
					role="tabpanel"
					aria-labelledby="settings-tab-config"
					hidden={tab !== 'config'}
					class="flex flex-col gap-3"
				>
					{#if configProblem}
						<div
							class="border-l-2 border-phase-work bg-phase-work/10 px-2.5 py-2 text-sm whitespace-pre-wrap"
							data-testid="settings-note"
						>
							{t('settings.setupHint')}
							{configProblem}
						</div>
					{/if}
					<h3 class="band-title mb-2">{t('settings.navConfig')}</h3>
					<form
						id="settings-form"
						class="flex flex-col gap-4"
						autocomplete="off"
						novalidate
						onsubmit={saveSettings}
					>

					<div class="flex flex-wrap gap-3">
						<div class="flex min-w-[150px] flex-1 flex-col gap-1">
							<span class="text-xs tracking-[0.04em] text-muted-foreground">{t('settings.agent')}</span>
							<Select
								options={agentSelectOptions}
								label={t('settings.agent')}
								testid="agent-select"
								bind:value={form.agent}
							/>
						</div>
						<label class="flex min-w-[150px] flex-1 flex-col gap-1">
							<span class="text-xs tracking-[0.04em] text-muted-foreground">{t('settings.model')}</span>
							<Input list="cfg-models" placeholder={t('settings.modelHint')} bind:value={form.model} />
							<datalist id="cfg-models">
								{#each models as model (model)}
									<option value={model}></option>
								{/each}
							</datalist>
						</label>
					</div>

					<div class="flex flex-wrap gap-3">
						<label class="flex min-w-[150px] flex-1 flex-col gap-1">
							<span class="text-xs tracking-[0.04em] text-muted-foreground">{t('settings.proxy')}</span>
							<Input spellcheck="false" placeholder="socks5h://127.0.0.1:10808" bind:value={form.proxy} />
						</label>
						<label class="flex min-w-[150px] flex-1 flex-col gap-1">
							<span class="text-xs tracking-[0.04em] text-muted-foreground">{t('settings.webPort')}</span>
							<Input type="number" min="0" max="65535" step="1" placeholder="8787" bind:value={form.webPort} />
						</label>
					</div>

					<div class="flex flex-wrap gap-3">
						<div class="flex min-w-[150px] flex-1 flex-col gap-1">
							<label
								for="settings-max-fix-rounds"
								class="text-xs tracking-[0.04em] text-muted-foreground"
							>
								{t('settings.maxFixRounds')}
							</label>
							<Input
								id="settings-max-fix-rounds"
								type="number"
								min={ROUNDS_MIN}
								max={ROUNDS_MAX}
								step="1"
								inputmode="numeric"
								required
								aria-describedby="settings-max-fix-rounds-hint"
								bind:value={form.maxFixRounds}
							/>
							<span id="settings-max-fix-rounds-hint" class="text-xs text-muted-foreground">
								{t('settings.maxFixRoundsHint')}
							</span>
						</div>
						<div class="flex min-w-[150px] flex-1 flex-col gap-1">
							<label
								for="settings-self-review-rounds"
								class="text-xs tracking-[0.04em] text-muted-foreground"
							>
								{t('settings.selfReviewRounds')}
							</label>
							<Input
								id="settings-self-review-rounds"
								type="number"
								min={ROUNDS_MIN}
								max={ROUNDS_MAX}
								step="1"
								inputmode="numeric"
								required
								aria-describedby="settings-self-review-rounds-hint"
								bind:value={form.selfReviewRounds}
							/>
							<span id="settings-self-review-rounds-hint" class="text-xs text-muted-foreground">
								{t('settings.selfReviewRoundsHint')}
							</span>
						</div>
						<div class="flex min-w-[150px] flex-1 flex-col gap-1">
							<label
								for="settings-implement-parallel"
								class="text-xs tracking-[0.04em] text-muted-foreground"
							>
								{t('settings.implementParallel')}
							</label>
							<Input
								id="settings-implement-parallel"
								type="number"
								min={PARALLEL_MIN}
								max={PARALLEL_MAX}
								step="1"
								inputmode="numeric"
								required
								aria-describedby="settings-implement-parallel-hint"
								bind:value={form.implementParallel}
							/>
							<span id="settings-implement-parallel-hint" class="text-xs text-muted-foreground">
								{t('settings.implementParallelHint')}
							</span>
						</div>
					</div>

					<div class="flex flex-wrap items-end gap-3">
						<label class="flex min-w-[150px] flex-1 flex-col gap-1">
							<span class="text-xs tracking-[0.04em] text-muted-foreground">{t('settings.updateProxy')}</span>
							<Input spellcheck="false" placeholder="gh-proxy.com" bind:value={form.updateProxy} />
						</label>
						<label class="flex items-center gap-1.5 pb-1 text-sm text-muted-foreground">
							<input type="checkbox" class="accent-phase-work" bind:checked={form.selfUpdate} />
							{t('settings.selfUpdate')}
						</label>
						<label class="flex items-center gap-1.5 pb-1 text-sm text-muted-foreground">
							<input type="checkbox" class="accent-phase-work" bind:checked={form.followMaster} />
							{t('settings.followMaster')}
						</label>
					</div>

					</form>

					{#if detected}
						<div class="flex flex-col gap-1 text-xs text-muted-foreground" data-testid="settings-detected">
							<div class="flex flex-wrap gap-3">
								<span>{t('settings.detectedAgents')}:</span>
								{#if detected.agents.length}
									{#each detected.agents as agent (agent.id)}
										<span class="text-phase-done">{agent.version ? agent.id + ' · ' + agent.version : agent.id}</span>
									{/each}
								{:else}
									<span>{t('settings.noAgents')}</span>
								{/if}
							</div>
							{#if detected.proxy}
								<div class="flex flex-wrap gap-3">
									<span>{t('settings.detectedProxy')}:</span>
									<span class="text-phase-done">{detected.proxy}</span>
								</div>
							{/if}
							{#if detected.repos.length}
								<div class="flex flex-wrap gap-3">
									<span>{t('settings.detectedRepos')}:</span>
									{#each detected.repos as repo (repo.repo)}
										<span class={repo.permission === 'admin' || repo.permission === 'write' ? 'text-phase-done' : 'text-phase-blocked'}>
											{repo.repo} · {repo.permission}{repo.error ? ' (' + repo.error + ')' : ''}
										</span>
									{/each}
								</div>
							{/if}
							{#if detected.error}
								<div class="flex flex-wrap gap-3"><span>!</span><span class="text-phase-blocked">{detected.error}</span></div>
							{/if}
						</div>
					{/if}
				</div>

				<div
					id="settings-update"
					role="tabpanel"
					aria-labelledby="settings-tab-update"
					hidden={tab !== 'update'}
					class="flex flex-col gap-3"
				>
					<h3 class="band-title mb-2">{t('settings.navUpdate')}</h3>
					<div class="flex flex-col gap-3 rounded-lg border p-4" data-testid="update-card">
						<div class="flex flex-wrap gap-4 text-sm text-muted-foreground">
							<span>version <b class="font-medium text-foreground" data-testid="settings-version">{configVersion}</b></span>
							<span>{updateStatus}</span>
						</div>
						{#if form.followMaster}
							<p class="m-0 text-sm text-muted-foreground" data-testid="update-follow-master">
								{t('settings.updateFollowMaster')}
							</p>
						{:else}
							<div class="flex flex-wrap items-center gap-2">
								<Button variant="outline" disabled={busy === 'check-update'} onclick={checkUpdate}>
									{t('settings.checkUpdate')}
								</Button>
								{#if update?.available}
									<Button variant="default" disabled={busy === 'install-update'} onclick={installUpdate}>
										{t('settings.installUpdate')}
									</Button>
								{/if}
							</div>
						{/if}
					</div>

					<div class="mt-3 rounded-lg border p-4" data-testid="settings-system">
						<h3 class="band-title mb-2">{t('settings.system')}</h3>
						<dl class="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1.5 text-sm">
							<dt class="text-muted-foreground">version</dt>
							<dd class="tabular-nums">{dashboard.data?.version || configVersion}</dd>
							<dt class="text-muted-foreground">{t('settings.pid')}</dt>
							<dd class="tabular-nums">{dashboard.data?.pid ?? '–'}</dd>
							<dt class="text-muted-foreground">{t('settings.identity')}</dt>
							<dd class="break-all">{dashboard.data?.identity ? '@' + dashboard.data.identity : '–'}</dd>
							<dt class="text-muted-foreground">{t('settings.transport')}</dt>
							<dd>
								{dashboard.data
									? dashboard.data.webhook
										? t('transport.smee')
										: t('transport.poll')
									: '–'}
							</dd>
							<dt class="text-muted-foreground">{t('settings.configFile')}</dt>
							<dd class="break-all">{dashboard.data?.configFile || configPath}</dd>
						</dl>
					</div>
				</div>
			</div>
		</div>

		<footer class="flex flex-wrap items-center gap-2 border-t bg-card px-5 py-3">
			<Button type="submit" form="settings-form" variant="default" disabled={busy === 'save'}>
				{t('settings.save')}
			</Button>
			<Button variant="outline" disabled={busy === 'detect'} onclick={runDetect}>{t('settings.detect')}</Button>
			<Button variant="outline" disabled={busy === 'restart'} onclick={restartEngine}>{t('settings.restart')}</Button>
			<Button variant="outline" onclick={loadConfig}>{t('settings.reload')}</Button>
			<span
				class={cn(
					'ml-auto text-xs text-muted-foreground',
					feedback.kind === 'ok' && 'text-phase-done',
					feedback.kind === 'fail' && 'text-phase-blocked'
				)}
				role="status"
				data-testid="settings-result"
			>
				{feedback.text}
			</span>
		</footer>
	</div>
</dialog>

<style>
	.settings-dialog {
		inline-size: min(760px, 94vw);
		max-inline-size: none;
		block-size: min(88dvh, 880px);
		max-block-size: none;
		margin: auto;
		padding: 0;
		border: 1px solid var(--border);
		border-radius: var(--radius-lg);
		background: var(--card);
		color: var(--card-foreground);
		box-shadow: var(--shadow-float);
	}

	.settings-dialog::backdrop {
		background: oklch(0 0 0 / 0.5);
		backdrop-filter: blur(2px);
	}

	/* The selected tab must not be signalled by colour alone (WCAG 1.4.1), so
	   it also carries a bar. The bar is a pseudo-element border, not a
	   background, so forced-colours mode keeps it and the tab never resizes. */
	[role='tab'] {
		position: relative;
	}

	[role='tab'][aria-selected='true']::after {
		content: '';
		position: absolute;
		inset: auto 0 0;
		border-block-end: 2px solid currentColor;
	}

	/* md and up: the tablist is a column, so the bar moves to the left edge. */
	@media (min-width: 48rem) {
		[role='tab'][aria-selected='true']::after {
			inset: 0 auto 0 0;
			border-block-end: 0;
			border-inline-start: 2px solid currentColor;
		}
	}
</style>
