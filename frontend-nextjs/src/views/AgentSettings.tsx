'use client';

import { useEffect, useMemo, useState } from 'react';
import type { CSSProperties } from 'react';
import { useParams } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import AdminLayout from '../components/AdminLayout';
import ProcedureEditor from '../components/ProcedureEditor';
import { Icon } from '../components/Icon';
import {
  api,
  type Agent,
  type BusinessHoursPayload,
  type PrechatMode,
  type WidgetCard,
  type WidgetStarter,
} from '../services/api';
import {
  validateAllowedWidgetOriginsText,
} from '../lib/widgetOrigins';
import { buildWidgetEmbedCode, isLoopbackOrigin } from '../lib/widgetEmbedCode';
import { useIsMobile } from '../hooks/useMediaQuery';
import { THEMES as WIDGET_THEMES } from '../design/widgetTheme';

interface AgentSettingsFormData {
  widget_title: string;
  widget_color: string;
  welcome_message: string;
  history_days: number;
  allowed_widget_origins: string[];
  rate_limit_per_minute: number;
  restricted_reply: string;
}

// The console accent (hsl(48 96% 49%), the logo's yellow). This is the only
// place the SPA may hold the value — it cannot import Python — and it must stay
// equal to internal/models/constants.go: DEFAULT_WIDGET_COLOR and to the widget's
// widget/src/theme.ts: ACCENT (spec contract C1, issue #48).
const DEFAULT_WIDGET_COLOR = '#F9CA02';
const DEFAULT_HISTORY_DAYS = 30;

/**
 * #73 — the three prechat policies, in the order the select renders them.
 * Mirrors `Literal["off", "optional", "required"]` in
 * `internal/models/constants.go` (`AgentUpdateRequest.prechat_mode`).
 */
const PRECHAT_MODES: PrechatMode[] = ['off', 'optional', 'required'];

/**
 * A missing or unexpected value reads as `off`: that is what the backend's
 * column default is, and it is the behaviour that changes nothing for an
 * operator who never touched this field.
 */
function normalizePrechatMode(value: string | null | undefined): PrechatMode {
  return value === 'optional' || value === 'required' ? value : 'off';
}

/* ---------------------------------------------------------------------------
 * Live widget preview (issue #48, acceptance item "the settings page renders a
 * live preview of the actual widget").
 *
 * The preview is not a second palette: every colour, radius, shadow, spacing
 * and type value below is read out of `WIDGET_THEMES` — the widget's own token
 * mirror (`widget/src/theme.ts`), which `widget/src/theme.test.ts` pins to
 * `frontend-nextjs/src/index.css`. Element order, radii and metrics copy
 * `widget/src/BasjooWidget.tsx` `createStyles()` one-for-one, so "what I picked"
 * and "what ships" cannot diverge. Only the operator's own `widget_color`
 * arrives as a value (it is the same `formData.widget_color` the embed reads).
 * ------------------------------------------------------------------------- */

/** The widget window is 380px wide; the preview is 360px so it still fits a
 * 375px viewport (24px card gutters) without horizontal overflow. */
const WIDGET_PREVIEW_WIDTH = 360;

type WidgetPreviewTheme = 'light' | 'dark';

function readPreviewTheme(): WidgetPreviewTheme {
	if (typeof document === 'undefined') return 'light';
	return document.documentElement.dataset.theme === 'dark' ? 'dark' : 'light';
}

/**
 * The widget's own accent-ramp helpers, mirrored for the preview: the shipped
 * widget darkens `themeColor` by 20 for the header gradient and lays a 15%
 * tint of the on-accent ink behind its controls. Same maths, same output.
 */
function previewParseColor(value: string): { r: number; g: number; b: number } | null {
	const raw = (value || '').trim();

	const hex = /^#([0-9a-f]{3}|[0-9a-f]{6})$/i.exec(raw);
	if (hex) {
		const digits = hex[1];
		const bytes =
			digits.length === 3
				? digits.split('').map((digit) => parseInt(digit + digit, 16))
				: [0, 2, 4].map((index) => parseInt(digits.slice(index, index + 2), 16));
		return { r: bytes[0], g: bytes[1], b: bytes[2] };
	}

	const hsl = /^hsla?\(\s*([\d.]+)(?:deg)?[\s,]+([\d.]+)%[\s,]+([\d.]+)%/i.exec(raw);
	if (hsl) {
		const hue = ((Number.parseFloat(hsl[1]) % 360) + 360) % 360;
		const saturation = Number.parseFloat(hsl[2]) / 100;
		const lightness = Number.parseFloat(hsl[3]) / 100;
		const chroma = (1 - Math.abs(2 * lightness - 1)) * saturation;
		const second = chroma * (1 - Math.abs(((hue / 60) % 2) - 1));
		const offset = lightness - chroma / 2;
		let rgb: [number, number, number];
		if (hue < 60) rgb = [chroma, second, 0];
		else if (hue < 120) rgb = [second, chroma, 0];
		else if (hue < 180) rgb = [0, chroma, second];
		else if (hue < 240) rgb = [0, second, chroma];
		else if (hue < 300) rgb = [second, 0, chroma];
		else rgb = [chroma, 0, second];
		return {
			r: Math.round((rgb[0] + offset) * 255),
			g: Math.round((rgb[1] + offset) * 255),
			b: Math.round((rgb[2] + offset) * 255),
		};
	}

	return null;
}

/** `adjustColor(color, -20)` — the header's darker gradient stop. */
function previewAdjustColor(color: string, amount: number): string {
	const parsed = previewParseColor(color);
	if (!parsed) return color;
	const clamp = (channel: number) => Math.max(0, Math.min(255, channel + amount));
	return `rgb(${clamp(parsed.r)}, ${clamp(parsed.g)}, ${clamp(parsed.b)})`;
}

/** `hexToRgba(color, alpha)` — used for the control tints. */
function previewTint(color: string, alpha: number): string {
	// An unparsable value falls back to the shipped default, never to a literal.
	const parsed = previewParseColor(color) ?? previewParseColor(DEFAULT_WIDGET_COLOR);
	if (!parsed) return color;
	return `rgba(${parsed.r}, ${parsed.g}, ${parsed.b}, ${alpha})`;
}

interface WidgetPreviewProps {
	title: string;
	color: string;
	welcomeMessage: string;
	userMessage: string;
	placeholder: string;
}

/**
 * The shipped widget's chat window, rendered with its own markup order and its
 * own token values. Decorative: the surrounding block carries the heading, the
 * preview itself is `aria-hidden` so a screen reader is never read a sample
 * conversation it cannot act on.
 */
function WidgetPreview({
	title,
	color,
	welcomeMessage,
	userMessage,
	placeholder,
}: WidgetPreviewProps) {
	const [theme, setTheme] = useState<WidgetPreviewTheme>(readPreviewTheme);

	useEffect(() => {
		setTheme(readPreviewTheme());
	}, []);

	const tokens = WIDGET_THEMES[theme];
	const accent = color || DEFAULT_WIDGET_COLOR;

	const frameStyle: CSSProperties = {
		// The widget ships `* { box-sizing: border-box }`; inline styles do not
		// inherit it, so every box below opts in explicitly.
		boxSizing: 'border-box',
		width: `${WIDGET_PREVIEW_WIDTH}px`,
		maxWidth: '100%',
		overflow: 'hidden',
		display: 'flex',
		flexDirection: 'column',
		background: tokens.surface,
		borderRadius: tokens.radiusLg,
		boxShadow: tokens.shadow3,
		fontFamily: tokens.fontText,
	};

	// `.basjoo-header` — accent gradient, display face, 20/24 padding.
	const headerStyle: CSSProperties = {
		background: `linear-gradient(135deg, ${accent} 0%, ${previewAdjustColor(accent, -20)} 100%)`,
		color: tokens.accentContrast,
		padding: `${tokens.space5} ${tokens.space6}`,
		display: 'flex',
		alignItems: 'center',
		justifyContent: 'space-between',
		flexShrink: 0,
	};

	// `.basjoo-header-title` — 18px/600 in the display face. The widget sets no
	// line-height here, so neither does the preview: adding one shifts the
	// baseline and is the single largest pixel delta between the two panes.
	const headerTitleStyle: CSSProperties = {
		display: 'flex',
		alignItems: 'center',
		gap: tokens.space3,
		fontFamily: tokens.fontDisplay,
		fontSize: '18px',
		fontWeight: 600,
		minWidth: 0,
	};

	// `.basjoo-close` — 32px control, radius-sm, 15% on-accent tint.
	const closeStyle: CSSProperties = {
		boxSizing: 'border-box',
		width: '32px',
		height: '32px',
		border: 'none',
		background: previewTint(tokens.accentContrast, 0.15),
		borderRadius: tokens.radiusSm,
		display: 'flex',
		alignItems: 'center',
		justifyContent: 'center',
		color: tokens.accentContrast,
		flexShrink: 0,
	};

	// `.basjoo-messages` — sunken ground, 20px padding, 16px gap.
	const messagesStyle: CSSProperties = {
		padding: tokens.space5,
		display: 'flex',
		flexDirection: 'column',
		gap: tokens.space4,
		background: tokens.surfaceSunken,
	};

	// `.basjoo-message` — the column that holds ONE bubble plus its timestamp.
	// The widget nests the time inside the message, so the preview must too:
	// a sibling timestamp would change the message height and shift everything
	// below it, which is exactly the kind of drift this preview exists to catch.
	const messageColumn = (align: 'flex-start' | 'flex-end'): CSSProperties => ({
		display: 'flex',
		flexDirection: 'column',
		alignItems: align,
		alignSelf: align,
		maxWidth: '85%',
		minWidth: 0,
		width: 'fit-content',
	});

	// `.basjoo-message-content` — shared box; the role rules below only paint it.
	const bubbleStyle = (background: string, color: string): CSSProperties => ({
		boxSizing: 'border-box',
		display: 'block',
		alignSelf: 'inherit',
		width: 'fit-content',
		maxWidth: '100%',
		minWidth: 0,
		padding: `${tokens.space3} ${tokens.space4}`,
		borderRadius: tokens.radiusLg,
		fontSize: '14px',
		lineHeight: tokens.leadingNormal,
		whiteSpace: 'pre-wrap',
		wordBreak: 'break-word',
		overflowWrap: 'anywhere',
		background,
		color,
	});

	// `.basjoo-message-assistant .basjoo-message-content`
	const assistantBubbleStyle: CSSProperties = {
		...bubbleStyle(tokens.surfaceRaised, tokens.textPrimary),
		borderBottomLeftRadius: tokens.radiusSm,
	};

	// `.basjoo-message-user .basjoo-message-content`
	const userBubbleStyle: CSSProperties = {
		...bubbleStyle(accent, tokens.accentContrast),
		borderBottomRightRadius: tokens.radiusSm,
	};

	const timeStyle: CSSProperties = {
		fontSize: '11px',
		color: tokens.textMuted,
		marginTop: tokens.space1,
		padding: `0 ${tokens.space1}`,
	};

	// `.basjoo-input-area` — surface ground, 1px top border, 16/20/24/20.
	const composerStyle: CSSProperties = {
		boxSizing: 'border-box',
		padding: `${tokens.space4} ${tokens.space5} ${tokens.space6} ${tokens.space5}`,
		borderTop: `1px solid ${tokens.border}`,
		display: 'flex',
		gap: tokens.space3,
		background: tokens.surface,
		flexShrink: 0,
	};

	// `.basjoo-input` — 48px tall, radius-lg, raised ground, 20px inset.
	const inputStyle: CSSProperties = {
		boxSizing: 'border-box',
		flex: 1,
		minWidth: 0,
		height: '48px',
		padding: `0 ${tokens.space5}`,
		border: `1px solid ${tokens.border}`,
		borderRadius: tokens.radiusLg,
		fontSize: '14px',
		fontFamily: tokens.fontText,
		background: tokens.surfaceRaised,
		color: tokens.textMuted,
		display: 'flex',
		alignItems: 'center',
		marginBottom: tokens.space2,
		marginLeft: tokens.space1,
	};

	// `.basjoo-send` — 48px accent disc with the on-accent ink.
	const sendStyle: CSSProperties = {
		boxSizing: 'border-box',
		width: '48px',
		height: '48px',
		border: 'none',
		borderRadius: tokens.radiusFull,
		background: accent,
		color: tokens.accentContrast,
		display: 'flex',
		alignItems: 'center',
		justifyContent: 'center',
		flexShrink: 0,
	};

	return (
		<div style={frameStyle} data-testid="widget-preview" aria-hidden="true">
			<div style={headerStyle} data-testid="widget-preview-header">
				<div style={headerTitleStyle}>
					<span
						style={{
							overflow: 'hidden',
							textOverflow: 'ellipsis',
							whiteSpace: 'nowrap',
						}}
					>
						{title}
					</span>
				</div>
				<div style={closeStyle}>
					<Icon name="close" size={16} />
				</div>
			</div>

			<div style={messagesStyle}>
				<div style={messageColumn('flex-start')}>
					<div style={assistantBubbleStyle}>{welcomeMessage}</div>
					<div style={timeStyle}>12:00</div>
				</div>
				<div style={messageColumn('flex-end')}>
					<div style={userBubbleStyle}>{userMessage}</div>
					<div style={{ ...timeStyle, textAlign: 'right' }}>12:00</div>
				</div>
			</div>

			<div style={composerStyle}>
				<div style={inputStyle}>{placeholder}</div>
				<div style={sendStyle}>
					<Icon name="send" size={20} />
				</div>
			</div>
		</div>
	);
}

type DisplayMode = 'bubble' | 'inline' | 'iframe';

/** #40: a starter row in the editor; every field is a string so the inputs stay controlled. */
interface StarterRow {
  label: string;
  action: 'message' | 'link';
  value: string;
  path: string;
}

/** #40: a card row in the editor. */
interface CardRow {
  logo: string;
  heading: string;
  text: string;
  action: string;
}

const DEFAULT_TRAFFIC_PERCENTAGE = 100;

function emptyStarterRow(): StarterRow {
  return { label: '', action: 'message', value: '', path: '' };
}

function emptyCardRow(): CardRow {
  return { logo: '', heading: '', text: '', action: '' };
}

function startersFromAgent(agent: Agent): StarterRow[] {
  const raw = agent.starters ?? [];
  if (!Array.isArray(raw) || raw.length === 0) return [];
  return raw.map((starter) => ({
    label: typeof starter?.label === 'string' ? starter.label : '',
    action: starter?.action === 'link' ? 'link' : 'message',
    value: typeof starter?.value === 'string'
      ? starter.value
      : (typeof starter?.url === 'string' ? starter.url : ''),
    path: typeof starter?.path === 'string' ? starter.path : '',
  }));
}

function cardsFromAgent(agent: Agent): CardRow[] {
  const raw = agent.widget_cards ?? [];
  if (!Array.isArray(raw) || raw.length === 0) return [];
  return raw.map((card) => ({
    logo: typeof card?.logo === 'string' ? card.logo : '',
    heading: typeof card?.heading === 'string' ? card.heading : '',
    text: typeof card?.text === 'string' ? card.text : '',
    action:
      (typeof card?.chat === 'string' && card.chat) ||
      (typeof card?.kb_search === 'string' && card.kb_search) ||
      (typeof card?.form === 'string' && card.form) ||
      '',
  }));
}

/** An empty row is dropped on save; a half-filled one is kept (the operator is mid-edit). */
function isRowEmpty(row: StarterRow | CardRow): boolean {
  return Object.values(row).every((value) => String(value).trim() === '');
}

/**
 * A regex the widget will actually have to compile. An invalid one is reported
 * here rather than silently shipped, but it never blocks the save — the widget
 * ignores bad patterns at runtime with a warning.
 */
function findInvalidPatterns(values: string[]): string[] {
  const invalid: string[] = [];
  for (const value of values) {
    if (!value.trim()) continue;
    try {
      new RegExp(value);
    } catch {
      invalid.push(value);
    }
  }
  return invalid;
}

/** Contract C6: `day` 0 = Monday, `start`/`end` are minutes from local midnight. */
interface BusinessHoursRange {
  day: number;
  start: number;
  end: number;
}

interface BusinessHoursConfig {
  timezone: string;
  schedule: BusinessHoursRange[];
}


/** 09:00–18:00, the shape most operators start from. */
const DEFAULT_START_MINUTES = 9 * 60;
const DEFAULT_END_MINUTES = 18 * 60;
const MINUTES_PER_DAY = 24 * 60;

function minutesToTimeInput(minutes: number): string {
  const clamped = Math.max(0, Math.min(MINUTES_PER_DAY, Math.round(minutes)));
  const hours = Math.floor(clamped / 60);
  const mins = clamped % 60;
  return `${String(hours).padStart(2, '0')}:${String(mins).padStart(2, '0')}`;
}

function timeInputToMinutes(value: string): number {
  const [hours, minutes] = value.split(':');
  const parsedHours = Number.parseInt(hours ?? '0', 10);
  const parsedMinutes = Number.parseInt(minutes ?? '0', 10);
  if (Number.isNaN(parsedHours) || Number.isNaN(parsedMinutes)) return 0;
  return Math.max(0, Math.min(MINUTES_PER_DAY, parsedHours * 60 + parsedMinutes));
}

/** `Intl.supportedValuesOf('timeZone')` where available, a short fallback list otherwise. */
const FALLBACK_TIMEZONES = [
  'UTC',
  'Asia/Shanghai',
  'Asia/Hong_Kong',
  'Asia/Tokyo',
  'Asia/Singapore',
  'Europe/London',
  'Europe/Paris',
  'America/New_York',
  'America/Los_Angeles',
  'Australia/Sydney',
];

function supportedTimezones(): string[] {
  const intl = Intl as typeof Intl & {
    supportedValuesOf?: (key: string) => string[];
  };
  if (typeof intl.supportedValuesOf === 'function') {
    try {
      const zones = intl.supportedValuesOf('timeZone');
      if (Array.isArray(zones) && zones.length > 0) return zones;
    } catch {
      // Older engines throw on an unknown key; fall through to the list.
    }
  }
  return FALLBACK_TIMEZONES;
}

function parseLines(value: string): string[] {
  return value
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
}

/**
 * Coerce whatever the backend stored into the editor's shape.
 *
 * An unparsable/absent config becomes `null` — "no hours configured", which the
 * backend treats as always online — instead of an empty schedule that would read
 * as "closed all week".
 */
function normalizeBusinessHours(
  raw: BusinessHoursPayload | null | undefined,
): BusinessHoursConfig | null {
  if (!raw || typeof raw !== 'object') return null;
  const timezone = typeof raw.timezone === 'string' ? raw.timezone : '';
  if (!timezone) return null;

  const rawSchedule = Array.isArray(raw.schedule) ? raw.schedule : [];
  const schedule: BusinessHoursRange[] = [];
  for (const entry of rawSchedule) {
    if (!entry || typeof entry !== 'object') continue;
    const item = entry as Record<string, unknown>;
    const day = Number(item.day);
    const start = Number(item.start);
    const end = Number(item.end);
    if (!Number.isFinite(day) || !Number.isFinite(start) || !Number.isFinite(end)) {
      continue;
    }
    schedule.push({
      day: Math.max(0, Math.min(6, Math.trunc(day))),
      start: Math.max(0, Math.min(MINUTES_PER_DAY, Math.trunc(start))),
      end: Math.max(0, Math.min(MINUTES_PER_DAY, Math.trunc(end))),
    });
  }

  return { timezone, schedule };
}

function formDataFromAgent(agent: Agent): AgentSettingsFormData {
  return {
    widget_title: agent.widget_title || '',
    widget_color: agent.widget_color || DEFAULT_WIDGET_COLOR,
    welcome_message: agent.welcome_message || '',
    history_days: agent.history_days || DEFAULT_HISTORY_DAYS,
    allowed_widget_origins: agent.allowed_widget_origins || [],
    rate_limit_per_minute: agent.rate_limit_per_minute ?? agent.rate_limit_per_hour ?? 20,
    restricted_reply: agent.restricted_reply ?? '',
  };
}

export default function AgentSettings() {
  const { t } = useTranslation('common');
  const { agentId: routeAgentId } = useParams<{ agentId?: string }>();
  const isMobile = useIsMobile();

  const [agent, setAgent] = useState<Agent | null>(null);
  const [formData, setFormData] = useState<AgentSettingsFormData | null>(null);
  const [originsText, setOriginsText] = useState<string>('');
  const [fixedFacts, setFixedFacts] = useState<string>('');
  const [fixedFactsSaving, setFixedFactsSaving] = useState(false);
  const [fixedFactsSaved, setFixedFactsSaved] = useState(false);
  const [fixedFactsError, setFixedFactsError] = useState<string | null>(null);
  // #73 prechat + disclosure: same explicit-save pattern as `fixedFacts` above.
  // Both fields already round-trip through `AgentConfig` / `AgentUpdateRequest`
  // (`prechat_mode` is off | optional | required, `ai_disclosure` is the
  // operator's own copy, rendered verbatim by the widget), so this is the only
  // surface they were missing.
  const [prechatMode, setPrechatMode] = useState<PrechatMode>('off');
  const [aiDisclosure, setAiDisclosure] = useState<string>('');
  const [prechatSaving, setPrechatSaving] = useState(false);
  const [prechatSaved, setPrechatSaved] = useState(false);
  const [prechatError, setPrechatError] = useState<string | null>(null);
  // #43 conversation policy: the business hours that decide handoff-adjacent
  // behaviour. #64 removed `escalation_rules`, the prompt block beside it.
  const [businessHours, setBusinessHours] = useState<BusinessHoursConfig | null>(null);
  const [awayMessage, setAwayMessage] = useState<string>('');
  // #40 install surface: the server-rendered loader's inputs.
  const [publicOrigin, setPublicOrigin] = useState<string | null>(null);
  const [publicOriginLoading, setPublicOriginLoading] = useState(true);
  const [embedCopied, setEmbedCopied] = useState(false);
  const [embedCopyError, setEmbedCopyError] = useState<string | null>(null);
  const [displayMode, setDisplayMode] = useState<DisplayMode>('bubble');
  const [inlineContainer, setInlineContainer] = useState<string>('');
  const [excludedPathsText, setExcludedPathsText] = useState<string>('');
  const [trafficPercentage, setTrafficPercentage] = useState<number>(
    DEFAULT_TRAFFIC_PERCENTAGE,
  );
  const [starterRows, setStarterRows] = useState<StarterRow[]>([]);
  const [cardRows, setCardRows] = useState<CardRow[]>([]);
  // #47 outbound webhooks. The secret is write-only: the API returns only
  // `webhook_secret_set`, so the input starts empty and an untouched field means
  // "keep the stored secret".
  const [webhookUrl, setWebhookUrl] = useState<string>('');
  const [webhookSecret, setWebhookSecret] = useState<string>('');
  const [webhookSecretSet, setWebhookSecretSet] = useState<boolean>(false);
  const timezoneOptions = useMemo(() => supportedTimezones(), []);
  // `businessHours.days` is an array in both locale files; i18next hands back
  // the raw value with `returnObjects`.
  const weekdayLabels = useMemo(() => {
    const labels = t('businessHours.days', { returnObjects: true });
    return Array.isArray(labels) ? (labels as string[]) : [];
  }, [t]);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [validationError, setValidationError] = useState<string | null>(null);
  const [saved, setSaved] = useState(false);

  useEffect(() => {
    loadAgent();
  }, [routeAgentId]);

  const loadAgent = async () => {
    setLoading(true);
    setError(null);
    try {
      let loadedAgent: Agent;
      if (routeAgentId) {
        loadedAgent = await api.getAgent(routeAgentId);
      } else {
        loadedAgent = await api.getDefaultAgent();
      }
      setAgent(loadedAgent);
      const data = formDataFromAgent(loadedAgent);
      setFormData(data);
      setOriginsText(data.allowed_widget_origins.join('\n'));
      setFixedFacts(loadedAgent.fixed_facts ?? '');
      setPrechatMode(normalizePrechatMode(loadedAgent.prechat_mode));
      setAiDisclosure(loadedAgent.ai_disclosure ?? '');
      setBusinessHours(normalizeBusinessHours(loadedAgent.business_hours ?? null));
      setAwayMessage(loadedAgent.away_message ?? '');
      // #40 install surface.
      setDisplayMode(
        loadedAgent.display_mode === 'inline' || loadedAgent.display_mode === 'iframe'
          ? loadedAgent.display_mode
          : 'bubble',
      );
      setInlineContainer(loadedAgent.inline_container ?? '');
      setExcludedPathsText((loadedAgent.excluded_paths ?? []).join('\n'));
      const percentage = loadedAgent.traffic_percentage;
      setTrafficPercentage(
        typeof percentage === 'number' && Number.isFinite(percentage)
          ? Math.max(0, Math.min(100, Math.round(percentage)))
          : DEFAULT_TRAFFIC_PERCENTAGE,
      );
      setStarterRows(startersFromAgent(loadedAgent));
      setCardRows(cardsFromAgent(loadedAgent));
      // #47 webhooks: URL is readable, the secret is not.
      setWebhookUrl(loadedAgent.webhook_url ?? '');
      setWebhookSecret('');
      setWebhookSecretSet(Boolean(loadedAgent.webhook_secret_set));

      // The embed code must come from the SERVER, never from
      // `window.location.origin`: a dashboard opened on localhost would hand
      // out a localhost snippet, which is the bug #40 fixes.
      setPublicOriginLoading(true);
      try {
        const origin = await api.getPublicOrigin(loadedAgent.id);
        setPublicOrigin(origin ?? null);
      } catch {
        setPublicOrigin(null);
      } finally {
        setPublicOriginLoading(false);
      }
    } catch (err) {
      setError(t('errors.loadFailed'));
    } finally {
      setLoading(false);
    }
  };

  // #40: one script tag pointing at the server-rendered loader. `publicOrigin`
  // comes from `/config:public`, so the snippet is right even on localhost.
  const embedCode = useMemo(() => {
    if (!agent) return '';
    return buildWidgetEmbedCode(agent.id, publicOrigin);
  }, [agent, publicOrigin]);

  const handleCopyEmbedCode = async () => {
    if (!embedCode) return;
    setEmbedCopyError(null);
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(embedCode);
      } else {
        // Older/insecure contexts: the same fallback the rest of the app uses.
        const textArea = document.createElement('textarea');
        textArea.value = embedCode;
        document.body.appendChild(textArea);
        textArea.select();
        document.execCommand('copy');
        document.body.removeChild(textArea);
      }
      setEmbedCopied(true);
      setTimeout(() => setEmbedCopied(false), 2000);
    } catch {
      setEmbedCopyError(t('install.copyFailed'));
    }
  };

  const handleSave = async () => {
    if (!agent || !formData) return;

    // Validate origins
    const { normalizedOrigins, invalidOrigins } = validateAllowedWidgetOriginsText(originsText);
    if (invalidOrigins.length > 0) {
      setValidationError(t('labels.embedWhitelistInvalid', { origins: invalidOrigins.join(', ') }));
      return;
    }
    setValidationError(null);

    // #40: an excluded path or a starter path that will not compile is reported
    // here instead of being shipped to every visitor's browser.
    const invalidPathPatterns = findInvalidPatterns([
      ...parseLines(excludedPathsText),
      ...starterRows.map((row) => row.path),
    ]);
    if (invalidPathPatterns.length > 0) {
      setValidationError(
        t('install.excludedPathsInvalid', { paths: invalidPathPatterns.join(', ') }),
      );
      return;
    }

    const excludedPaths = parseLines(excludedPathsText);
    const starters: WidgetStarter[] = starterRows
      .filter((row) => !isRowEmpty(row) && row.label.trim())
      .map((row) => ({
        label: row.label.trim(),
        action: row.action,
        value: row.value.trim(),
        path: row.path.trim() ? row.path.trim() : undefined,
      }));
    const cards: WidgetCard[] = cardRows
      .filter((row) => !isRowEmpty(row))
      .map((row) => ({
        logo: row.logo.trim() ? row.logo.trim() : undefined,
        heading: row.heading.trim() ? row.heading.trim() : undefined,
        text: row.text.trim() ? row.text.trim() : undefined,
        chat: row.action.trim() ? row.action.trim() : undefined,
      }));

    setSaving(true);
    try {
      const updates: Partial<Agent> = {
        widget_title: formData.widget_title,
        widget_color: formData.widget_color,
        welcome_message: formData.welcome_message,
        history_days: formData.history_days,
        allowed_widget_origins: normalizedOrigins,
        rate_limit_per_minute: typeof formData.rate_limit_per_minute === 'number' ? formData.rate_limit_per_minute : 20,
        restricted_reply: formData.restricted_reply ?? '',
        business_hours: businessHours,
        away_message: awayMessage.trim() ? awayMessage.trim() : null,
        // #40: the install surface rides the same save.
        display_mode: displayMode,
        inline_container: inlineContainer.trim() ? inlineContainer.trim() : null,
        excluded_paths: excludedPaths,
        traffic_percentage: trafficPercentage,
        starters: starters,
        widget_cards: cards,
        // #47: `null` clears the endpoint; an untouched secret field is omitted
        // so the stored (encrypted) secret survives an unrelated save.
        webhook_url: webhookUrl.trim() ? webhookUrl.trim() : null,
        ...(webhookSecret.trim() ? { webhook_secret: webhookSecret.trim() } : {}),
      };
      const updatedAgent = await api.updateAgent(agent.id, updates);
      setAgent(updatedAgent);
      setFormData(formDataFromAgent(updatedAgent));
      setBusinessHours(normalizeBusinessHours(updatedAgent.business_hours ?? null));
      setAwayMessage(updatedAgent.away_message ?? '');
      setOriginsText(normalizedOrigins.join('\n'));
      setStarterRows(startersFromAgent(updatedAgent));
      setCardRows(cardsFromAgent(updatedAgent));
      setExcludedPathsText((updatedAgent.excluded_paths ?? []).join('\n'));
      setWebhookUrl(updatedAgent.webhook_url ?? '');
      setWebhookSecret('');
      setWebhookSecretSet(Boolean(updatedAgent.webhook_secret_set));
      setSaved(true);
      setTimeout(() => setSaved(false), 2000);
    } catch (err) {
      setError(t('errors.saveFailed'));
    } finally {
      setSaving(false);
    }
  };

  const updateField = <K extends keyof AgentSettingsFormData>(field: K, value: AgentSettingsFormData[K]) => {
    if (!formData) return;
    setFormData({ ...formData, [field]: value });
    setValidationError(null);
  };

  /**
   * Fixed facts are their own PUT (`/agents/{id}/fixed-facts`), not part of the
   * agent PATCH: they are injected into every prompt ahead of the KB passages,
   * so they get an explicit save instead of riding the general form.
   */
  const handleSaveFixedFacts = async () => {
    if (!agent || fixedFactsSaving) return;
    setFixedFactsSaving(true);
    setFixedFactsError(null);
    try {
      const result = await api.updateFixedFacts(
        agent.id,
        fixedFacts.trim() ? fixedFacts : null,
      );
      setFixedFacts(result.fixed_facts ?? '');
      setFixedFactsSaved(true);
      setTimeout(() => setFixedFactsSaved(false), 2000);
    } catch (err) {
      setFixedFactsError(t('errors.saveFailed'));
    } finally {
      setFixedFactsSaving(false);
    }
  };

  /**
   * #73 prechat form + AI disclosure. Both are part of the agent payload
   * (`AgentConfig.prechat_mode` / `.ai_disclosure`), so they ride the ordinary
   * agent update — there is no dedicated sub-route for them, unlike fixed
   * facts. The save is explicit so an untouched form never publishes a policy
   * change by accident.
   */
  const handleSavePrechat = async () => {
    if (!agent || prechatSaving) return;
    setPrechatSaving(true);
    setPrechatError(null);
    try {
      const updatedAgent = await api.updateAgent(agent.id, {
        prechat_mode: prechatMode,
        // An empty box clears the disclosure; the backend treats an empty
        // string exactly like a null ("nothing rendered").
        ai_disclosure: aiDisclosure.trim() ? aiDisclosure.trim() : null,
      });
      setAgent(updatedAgent);
      setPrechatMode(normalizePrechatMode(updatedAgent.prechat_mode));
      setAiDisclosure(updatedAgent.ai_disclosure ?? '');
      setPrechatSaved(true);
      setTimeout(() => setPrechatSaved(false), 2000);
    } catch (err) {
      setPrechatError(t('errors.saveFailed'));
    } finally {
      setPrechatSaving(false);
    }
  };

  /**
   * #43 business-hours editor. The config is `null` until the operator picks a
   * timezone, which is what the backend reads as "always online".
   */
  const updateBusinessHours = (next: BusinessHoursConfig | null) => {
    setBusinessHours(next);
    setValidationError(null);
  };

  const handleTimezoneChange = (timezone: string) => {
    if (!timezone) {
      updateBusinessHours(null);
      return;
    }
    updateBusinessHours({
      timezone,
      schedule: businessHours?.schedule ?? [],
    });
  };

  const handleAddRange = () => {
    if (!businessHours) return;
    updateBusinessHours({
      ...businessHours,
      schedule: [
        ...businessHours.schedule,
        { day: 0, start: DEFAULT_START_MINUTES, end: DEFAULT_END_MINUTES },
      ],
    });
  };

  const handleUpdateRange = (
    index: number,
    patch: Partial<BusinessHoursRange>,
  ) => {
    if (!businessHours) return;
    updateBusinessHours({
      ...businessHours,
      schedule: businessHours.schedule.map((range, position) =>
        position === index ? { ...range, ...patch } : range,
      ),
    });
  };

  const handleRemoveRange = (index: number) => {
    if (!businessHours) return;
    updateBusinessHours({
      ...businessHours,
      schedule: businessHours.schedule.filter((_range, position) => position !== index),
    });
  };

  // --- #40: repeatable starter / card rows (add + remove, no drag-and-drop) ---

  const updateStarterRow = (index: number, patch: Partial<StarterRow>) => {
    setStarterRows((rows) =>
      rows.map((row, position) => (position === index ? { ...row, ...patch } : row)),
    );
  };

  const handleAddStarter = () => {
    setStarterRows((rows) => [...rows, emptyStarterRow()]);
  };

  const handleRemoveStarter = (index: number) => {
    setStarterRows((rows) => rows.filter((_row, position) => position !== index));
  };

  const updateCardRow = (index: number, patch: Partial<CardRow>) => {
    setCardRows((rows) =>
      rows.map((row, position) => (position === index ? { ...row, ...patch } : row)),
    );
  };

  const handleAddCard = () => {
    setCardRows((rows) => [...rows, emptyCardRow()]);
  };

  const handleRemoveCard = (index: number) => {
    setCardRows((rows) => rows.filter((_row, position) => position !== index));
  };

  if (loading) {
    return (
      <AdminLayout>
        <div className="admin-page">
          <p className="field-hint" role="status">
            {t('status.loading')}
          </p>
          <div className="list" aria-busy="true">
            {[0, 1, 2].map((index) => (
              <div key={index} className="list-row">
                <div className="skeleton skeleton-text" style={{ width: '100%' }} />
              </div>
            ))}
          </div>
        </div>
      </AdminLayout>
    );
  }

  if (error && !agent) {
    return (
      <AdminLayout>
        <div className="admin-page">
          <div className="empty">
            <p className="empty-title" role="alert">
              {error}
            </p>
          </div>
        </div>
      </AdminLayout>
    );
  }

  return (
    <AdminLayout>
      <div className="admin-page" data-testid="agent-settings-page">
        <header className="page-header">
          <div style={{ minWidth: 0 }}>
            <h1 className="page-title">{t('navigation.agentSettings')}</h1>
            <p className="page-subtitle">{t('labels.configAgentSettings')}</p>
          </div>
          <div className="page-actions">
            <button
              type="button"
              className="btn btn-primary btn-icon"
              onClick={handleSave}
              disabled={saving}
              aria-label={t('buttons.save')}
              title={saving ? t('status.saving') : t('buttons.save')}
              aria-busy={saving}
            >
              {saving ? (
                <div className="spinner" style={{ width: '14px', height: '14px' }} />
              ) : (
                <Icon name="save" size={16} />
              )}
            </button>
          </div>
        </header>

        {validationError && (
          <div
            role="alert"
            style={{
              padding: 'var(--space-3) var(--space-4)',
              marginBottom: 'var(--space-4)',
              background: 'var(--color-error-bg)',
              border: '1px solid var(--color-error)',
              borderRadius: 'var(--radius-md)',
              color: 'var(--color-error)',
              fontSize: 'var(--text-sm)',
              lineHeight: 'var(--leading-normal)',
            }}
          >
            {validationError}
          </div>
        )}

        {saved && (
          <div
            role="status"
            aria-live="polite"
            style={{
              padding: 'var(--space-3) var(--space-4)',
              marginBottom: 'var(--space-4)',
              background: 'var(--color-success-bg)',
              border: '1px solid var(--color-success)',
              borderRadius: 'var(--radius-md)',
              color: 'var(--color-success)',
              fontSize: 'var(--text-sm)',
              lineHeight: 'var(--leading-normal)',
            }}
          >
            {t('labels.settingsSaved')}
          </div>
        )}


        {/* #63: grouping in prompt-assembly order (D1). */}
        <h2 className="h2" data-testid="settings-group-define-ai">
          {t('settingsGroups.defineAi')}
        </h2>
        <p className="page-subtitle" style={{ marginTop: 0, marginBottom: "var(--space-4)" }}>
          {t('settingsGroups.defineAiDesc')}
        </p>
        {/* #63/D1: 人设 and the model config are edited in the Playground's AI
            settings pane, not here. Say so, or "定义 AI" looks like it is missing
            its first field. */}
        <p className="field-hint" data-testid="settings-group-define-ai-persona-pointer">
          {t('settingsGroups.defineAiPersonaPointer')}
        </p>
        {/* AI conversation limit */}
        <section className="card">
          <div className="card-header">
            <h2 className="card-title">{t('labels.aiConversationLimit')}</h2>
          </div>
          <p className="page-subtitle" style={{ marginTop: 0, marginBottom: 'var(--space-4)' }}>
            {t('labels.aiConversationLimitDesc')}
          </p>

          <div
            style={{
              display: 'flex',
              flexDirection: isMobile ? 'column' : 'row',
              gap: 'var(--space-4)',
              alignItems: isMobile ? 'stretch' : 'flex-start',
              marginBottom: 'var(--space-4)',
            }}
          >
            <div className="field" style={{ marginBottom: 0 }}>
              <label className="field-label" htmlFor="rate_limit_per_minute">
                {t('labels.perMinuteLimit')}
              </label>
              <input
                id="rate_limit_per_minute"
                className="input"
                type="number"
                value={formData?.rate_limit_per_minute ?? 20}
                onChange={(e) => {
                  const value = e.target.value === '' ? 0 : parseInt(e.target.value, 10);
                  updateField('rate_limit_per_minute', isNaN(value) ? 0 : value);
                }}
                min={0}
                style={{ width: '120px' }}
              />
              <p className="field-hint">{t('labels.zeroMeansNoLimit')}</p>
            </div>
          </div>

          <div className="field" style={{ marginBottom: 0 }}>
            <label className="field-label" htmlFor="restricted_reply">
              {t('labels.restrictedReplyLabel')}
            </label>
            <textarea
              id="restricted_reply"
              className="input textarea"
              value={formData?.restricted_reply || ''}
              onChange={(e) => updateField('restricted_reply', e.target.value)}
              rows={2}
              placeholder={t('labels.restrictedReplyPlaceholder')}
            />
            <p className="field-hint">{t('labels.restrictedReplyDesc')}</p>
          </div>
        </section>
        {/* Procedures — one step per turn (#39).
            #63: the "when this takes effect" hint sits here, in the group
            header, because the editor itself is a shared component. */}
        <p className="field-hint" data-testid="procedures-when-hint">
          {t('procedures.whenHint')}
        </p>
        {agent && <ProcedureEditor agentId={agent.id} />}

        {/* #63: grouping in prompt-assembly order (D1). */}
        <h2 className="h2" data-testid="settings-group-materials">
          {t('settingsGroups.materials')}
        </h2>
        <p className="page-subtitle" style={{ marginTop: 0, marginBottom: "var(--space-4)" }}>
          {t('settingsGroups.materialsDesc')}
        </p>
        {/* #63/D1: the other half of 给它资料 is the Q&A panel, which lives on the
            knowledge base, not here — say where it is so the group is complete. */}
        <p className="field-hint" data-testid="settings-group-materials-qa-pointer">
          {t('settingsGroups.materialsQaPointer')}
        </p>
        {/* Fixed facts — injected ahead of every KB passage (#39) */}
        <section className="card" data-testid="agent-fixed-facts-card">
          <div className="card-header">
            <h2 className="card-title">{t('fixedFacts.title')}</h2>
            <div className="page-actions">
              <button
                type="button"
                className="btn btn-primary"
                onClick={handleSaveFixedFacts}
                disabled={fixedFactsSaving}
                aria-busy={fixedFactsSaving}
              >
                {fixedFactsSaving ? (
                  <div className="spinner" style={{ width: '14px', height: '14px' }} />
                ) : null}
                {t('fixedFacts.save')}
              </button>
            </div>
          </div>

          <p className="page-subtitle" style={{ marginTop: 0, marginBottom: 'var(--space-4)' }}>
            {t('fixedFacts.description')}
          </p>

          <div className="field" style={{ marginBottom: 0 }}>
            <label className="field-label" htmlFor="fixed_facts">
              {t('fixedFacts.label')}
            </label>
            <textarea
              id="fixed_facts"
              className="input textarea"
              value={fixedFacts}
              onChange={(e) => {
                setFixedFacts(e.target.value);
                setFixedFactsSaved(false);
                setFixedFactsError(null);
              }}
              rows={6}
              placeholder={t('fixedFacts.placeholder')}
            />
            <p className="field-hint">{t('fixedFacts.hint')}</p>
            <p className="field-hint">{t('fixedFacts.linkHint')}</p>
            {/* #63: when this takes effect, and the contrast with the Q&A panel. */}
            <p className="field-hint" data-testid="fixed-facts-when-hint">
              {t('fixedFacts.whenHint')}
            </p>
            <p className="field-hint" data-testid="fixed-facts-vs-qa">
              {t('fixedFacts.vsQaHint')}
            </p>
            {fixedFactsError && (
              <p role="alert" className="field-error">
                {fixedFactsError}
              </p>
            )}
            {fixedFactsSaved && (
              <p role="status" aria-live="polite" className="field-hint">
                {t('labels.settingsSaved')}
              </p>
            )}
          </div>
        </section>
        {/* #63: 何时转人工 — the only handoff-adjacent control that survived
            #64 (business hours decided when the composer closes). */}
        <h2 className="h2" data-testid="settings-group-handoff">
          {t('settingsGroups.handoff')}
        </h2>
        <p className="page-subtitle" style={{ marginTop: 0, marginBottom: "var(--space-4)" }}>
          {t('settingsGroups.handoffDesc')}
        </p>
        <section className="card" data-testid="agent-business-hours-card">
          <div className="card-header">
            <h2 className="card-title">{t('businessHours.title')}</h2>
          </div>

          <p className="page-subtitle" style={{ marginTop: 0, marginBottom: 'var(--space-4)' }}>
            {t('businessHours.description')}
          </p>

          {/* #63: when this takes effect. */}
          <p className="field-hint" data-testid="business-hours-when-hint">
            {t('businessHours.whenHint')}
          </p>

          <div className="field">
            <label className="field-label" htmlFor="business_hours_timezone">
              {t('businessHours.timezone')}
            </label>
            <select
              id="business_hours_timezone"
              className="input"
              value={businessHours?.timezone ?? ''}
              onChange={(e) => handleTimezoneChange(e.target.value)}
            >
              <option value="">{t('businessHours.timezonePlaceholder')}</option>
              {timezoneOptions.map((zone) => (
                <option key={zone} value={zone}>
                  {zone}
                </option>
              ))}
            </select>
          </div>

          <div className="field">
            <span className="field-label">{t('businessHours.schedule')}</span>
            {!businessHours || businessHours.schedule.length === 0 ? (
              <p className="field-hint" data-testid="business-hours-empty">
                {t('businessHours.empty')}
              </p>
            ) : (
              <ul
                className="list"
                data-testid="business-hours-ranges"
                style={{ marginTop: 'var(--space-2)' }}
              >
                {businessHours.schedule.map((range, index) => (
                  <li
                    key={`${range.day}-${index}`}
                    className="list-row"
                    style={{
                      display: 'flex',
                      flexWrap: isMobile ? 'wrap' : 'nowrap',
                      alignItems: 'center',
                      gap: 'var(--space-2)',
                    }}
                  >
                    <select
                      className="input"
                      aria-label={`${t('businessHours.day')} ${index + 1}`}
                      value={range.day}
                      onChange={(e) =>
                        handleUpdateRange(index, {
                          day: Number.parseInt(e.target.value, 10),
                        })
                      }
                      style={{ width: isMobile ? '100%' : '130px' }}
                    >
                      {weekdayLabels.map((label, day) => (
                        <option key={label} value={day}>
                          {label}
                        </option>
                      ))}
                    </select>

                    <input
                      className="input"
                      type="time"
                      aria-label={`${t('businessHours.start')} ${index + 1}`}
                      value={minutesToTimeInput(range.start)}
                      onChange={(e) =>
                        handleUpdateRange(index, {
                          start: timeInputToMinutes(e.target.value),
                        })
                      }
                      style={{ width: '120px' }}
                    />

                    <input
                      className="input"
                      type="time"
                      aria-label={`${t('businessHours.end')} ${index + 1}`}
                      value={minutesToTimeInput(range.end)}
                      onChange={(e) =>
                        handleUpdateRange(index, {
                          end: timeInputToMinutes(e.target.value),
                        })
                      }
                      style={{ width: '120px' }}
                    />

                    <button
                      type="button"
                      className="btn btn-icon"
                      aria-label={t('businessHours.removeRange')}
                      title={t('businessHours.removeRange')}
                      style={{ minWidth: 44, minHeight: 44 }}
                      onClick={() => handleRemoveRange(index)}
                    >
                      <Icon name="close" size={16} />
                    </button>
                  </li>
                ))}
              </ul>
            )}

            <div className="page-actions" style={{ marginTop: 'var(--space-3)' }}>
              <button
                type="button"
                className="btn btn-secondary"
                data-testid="business-hours-add"
                onClick={handleAddRange}
                disabled={!businessHours}
              >
                {t('businessHours.addRange')}
              </button>
            </div>
            <p className="field-hint">{t('businessHours.overnightHint')}</p>
          </div>

          <div className="field" style={{ marginBottom: 0 }}>
            <label className="field-label" htmlFor="away_message">
              {t('businessHours.awayMessage')}
            </label>
            <textarea
              id="away_message"
              className="input textarea"
              value={awayMessage}
              onChange={(e) => setAwayMessage(e.target.value)}
              rows={2}
              placeholder={t('businessHours.awayMessagePlaceholder')}
            />
            <p className="field-hint">{t('businessHours.awayMessageHint')}</p>
            <p className="field-hint" data-testid="away-message-when-hint">
              {t('businessHours.awayMessageWhenHint')}
            </p>
          </div>
        </section>

        {/* #73: the prechat form and the AI disclosure. Both are widget-side
            behaviour that changes what a visitor sees before the first send, so
            they sit in the same "when a human takes over" group as the clock. */}
        <section className="card" data-testid="agent-prechat-card">
          <div className="card-header">
            <h2 className="card-title">{t('prechat.title')}</h2>
            <div className="page-actions">
              <button
                type="button"
                className="btn btn-primary"
                data-testid="prechat-save"
                onClick={handleSavePrechat}
                disabled={prechatSaving}
                aria-busy={prechatSaving}
              >
                {prechatSaving ? (
                  <div className="spinner" style={{ width: '14px', height: '14px' }} />
                ) : null}
                {t('prechat.save')}
              </button>
            </div>
          </div>

          <p className="page-subtitle" style={{ marginTop: 0, marginBottom: 'var(--space-4)' }}>
            {t('prechat.description')}
          </p>

          <div className="field">
            <label className="field-label" htmlFor="prechat_mode">
              {t('prechat.modeLabel')}
            </label>
            <select
              id="prechat_mode"
              className="input"
              data-testid="prechat-mode"
              value={prechatMode}
              onChange={(e) => {
                setPrechatMode(normalizePrechatMode(e.target.value));
                setPrechatSaved(false);
                setPrechatError(null);
              }}
            >
              {PRECHAT_MODES.map((mode) => (
                <option key={mode} value={mode}>
                  {t(`prechat.modes.${mode}`)}
                </option>
              ))}
            </select>
            <p className="field-hint" data-testid="prechat-mode-hint">
              {t(`prechat.modeHints.${prechatMode}`)}
            </p>
          </div>

          <div className="field" style={{ marginBottom: 0 }}>
            <label className="field-label" htmlFor="ai_disclosure">
              {t('prechat.disclosureLabel')}
            </label>
            <textarea
              id="ai_disclosure"
              className="input textarea"
              data-testid="agent-ai-disclosure"
              value={aiDisclosure}
              onChange={(e) => {
                setAiDisclosure(e.target.value);
                setPrechatSaved(false);
                setPrechatError(null);
              }}
              rows={3}
              maxLength={500}
              placeholder={t('prechat.disclosurePlaceholder')}
            />
            <p className="field-hint">{t('prechat.disclosureHint')}</p>
            {prechatError && (
              <p role="alert" className="field-error">
                {prechatError}
              </p>
            )}
            {prechatSaved && (
              <p role="status" aria-live="polite" className="field-hint">
                {t('labels.settingsSaved')}
              </p>
            )}
          </div>
        </section>

        {/* #63: grouping in prompt-assembly order (D1). */}
        <h2 className="h2" data-testid="settings-group-install">
          {t('settingsGroups.install')}
        </h2>
        <p className="page-subtitle" style={{ marginTop: 0, marginBottom: "var(--space-4)" }}>
          {t('settingsGroups.installDesc')}
        </p>
        {/* Widget appearance + embed code */}
        <section className="card">
          <div className="card-header">
            <h2 className="card-title">{t('settings.widgetSettings')}</h2>
          </div>

          {/* #63: when this takes effect. */}
          <p className="field-hint" data-testid="widget-appearance-when-hint">
            {t('settings.widgetAppearanceWhenHint')}
          </p>

          {/*
           * The fields and the live preview sit side by side on desktop and
           * stack at 375px. The preview is 360px wide (the widget window is
           * 380px) so it always fits inside the card without overflow.
           */}
          <div
            style={{
              display: 'flex',
              flexDirection: isMobile ? 'column' : 'row',
              gap: 'var(--space-6)',
              alignItems: 'flex-start',
            }}
          >
            <div style={{ flex: '1 1 280px', minWidth: 0, width: '100%' }}>
              <div className="field">
                <label className="field-label" htmlFor="widget_title">
                  {t('labels.widgetTitle')}
                </label>
                <input
                  id="widget_title"
                  className="input"
                  type="text"
                  value={formData?.widget_title || ''}
                  onChange={(e) => updateField('widget_title', e.target.value)}
                />
              </div>

              <div className="field" style={{ marginBottom: 0 }}>
                <label className="field-label" htmlFor="widget_color">
                  {t('labels.themeColor')}
                </label>
                <input
                  id="widget_color"
                  className="input"
                  type="color"
                  value={formData?.widget_color || DEFAULT_WIDGET_COLOR}
                  onChange={(e) => updateField('widget_color', e.target.value)}
                  style={{
                    width: '60px',
                    minHeight: '40px',
                    padding: 'var(--space-1)',
                    cursor: 'pointer',
                  }}
                />
              </div>
            </div>

            {/* The shipped widget, painted with its own token set. */}
            <div style={{ flex: '0 0 auto', maxWidth: '100%', minWidth: 0 }}>
              <p className="field-label" style={{ marginBottom: 'var(--space-2)' }}>
                {t('settings.widgetPreview.title')}
              </p>
              <WidgetPreview
                title={formData?.widget_title || ''}
                color={formData?.widget_color || DEFAULT_WIDGET_COLOR}
                welcomeMessage={formData?.welcome_message || ''}
                userMessage={t('settings.widgetPreview.sampleUserMessage')}
                placeholder={t('settings.widgetPreview.samplePlaceholder')}
              />
            </div>
          </div>

          <div className="field">
            <label className="field-label" htmlFor="welcome_message">
              {t('labels.welcomeMessage')}
            </label>
            <textarea
              id="welcome_message"
              className="input textarea"
              value={formData?.welcome_message || ''}
              onChange={(e) => updateField('welcome_message', e.target.value)}
              rows={3}
            />
          </div>

          <div className="field">
            <label className="field-label" htmlFor="history_days">
              {t('labels.historyRetention')}
            </label>
            <input
              id="history_days"
              className="input"
              type="number"
              value={formData?.history_days || DEFAULT_HISTORY_DAYS}
              onChange={(e) => updateField('history_days', parseInt(e.target.value, 10) || DEFAULT_HISTORY_DAYS)}
              min={1}
              max={365}
              style={{ width: '120px' }}
            />
          </div>

          <div className="field" style={{ marginBottom: 0 }}>
            <label className="field-label" htmlFor="allowed_widget_origins">
              {t('labels.embedWhitelist')}
            </label>
            <textarea
              id="allowed_widget_origins"
              className="input textarea"
              value={originsText}
              onChange={(e) => {
                setOriginsText(e.target.value);
                setValidationError(null);
              }}
              rows={3}
              placeholder={t('placeholders.embedWhitelist')}
            />
            <p className="field-hint">{t('labels.embedWhitelistFormatHint')}</p>
            <p className="field-hint" data-testid="embed-whitelist-when-hint">
              {t('labels.embedWhitelistWhenHint')}
            </p>
          </div>
        </section>
        {/* #40 install surface: display mode, excluded paths, rollout */}
        <section className="card" data-testid="agent-install-card">
          <div className="card-header">
            <h2 className="card-title">{t('install.title')}</h2>
          </div>

          {/* #63: the description starts with WHAT it is, not with a detail. */}
          <p className="page-subtitle" style={{ marginTop: 0, marginBottom: 'var(--space-4)' }}>
            {t('install.description')}
          </p>

          <div className="field">
            <label className="field-label" htmlFor="display_mode">
              {t('install.displayMode')}
            </label>
            <select
              id="display_mode"
              className="input"
              data-testid="install-display-mode"
              value={displayMode}
              onChange={(e) => setDisplayMode(e.target.value as DisplayMode)}
            >
              <option value="bubble">{t('install.displayModeBubble')}</option>
              <option value="inline">{t('install.displayModeInline')}</option>
              <option value="iframe">{t('install.displayModeIframe')}</option>
            </select>
            {/* #63: one line per mode, so the difference is readable without
                switching the select. */}
            <p className="field-hint" data-testid="install-display-mode-diff">
              {t('install.displayModeDiffBubble')}
            </p>
            <p className="field-hint">{t('install.displayModeDiffInline')}</p>
            <p className="field-hint">{t('install.displayModeDiffIframe')}</p>
            <p className="field-hint">{t('install.displayModeHint')}</p>
            <p className="field-hint" data-testid="install-display-mode-when-hint">
              {t('install.displayModeWhenHint')}
            </p>
          </div>

          {displayMode !== 'bubble' && (
            <div className="field">
              <label className="field-label" htmlFor="inline_container">
                {t('install.inlineContainer')}
              </label>
              <input
                id="inline_container"
                className="input"
                type="text"
                value={inlineContainer}
                onChange={(e) => setInlineContainer(e.target.value)}
                placeholder={t('install.inlineContainerPlaceholder')}
              />
              <p className="field-hint">{t('install.inlineContainerHint')}</p>
              <p className="field-hint" data-testid="install-inline-container-when-hint">
                {t('install.inlineContainerWhenHint')}
              </p>
            </div>
          )}

          <div className="field">
            <label className="field-label" htmlFor="excluded_paths">
              {t('install.excludedPaths')}
            </label>
            <textarea
              id="excluded_paths"
              className="input textarea"
              data-testid="install-excluded-paths"
              value={excludedPathsText}
              onChange={(e) => setExcludedPathsText(e.target.value)}
              rows={3}
              placeholder={t('install.excludedPathsPlaceholder')}
            />
            <p className="field-hint">{t('install.excludedPathsHint')}</p>
            <p className="field-hint" data-testid="install-excluded-paths-when-hint">
              {t('install.excludedPathsWhenHint')}
            </p>
          </div>

          <div className="field" style={{ marginBottom: 0 }}>
            <label className="field-label" htmlFor="traffic_percentage">
              {t('install.trafficPercentage')}
            </label>
            <input
              id="traffic_percentage"
              className="input"
              type="number"
              data-testid="install-traffic"
              value={trafficPercentage}
              onChange={(e) => {
                const parsed = Number.parseInt(e.target.value, 10);
                const next = Number.isNaN(parsed) ? 0 : Math.max(0, Math.min(100, parsed));
                setTrafficPercentage(next);
              }}
              min={0}
              max={100}
              style={{ width: '120px' }}
            />
            <p className="field-hint">{t('install.trafficPercentageHint')}</p>
            <p className="field-hint" data-testid="install-traffic-when-hint">
              {t('install.trafficPercentageWhenHint')}
            </p>
          </div>
        </section>
        {/* #40: entry cards */}
        <section className="card" data-testid="agent-cards-card">
          <div className="card-header">
            <h2 className="card-title">{t('install.cards')}</h2>
          </div>

          <p className="page-subtitle" style={{ marginTop: 0, marginBottom: 'var(--space-4)' }}>
            {t('install.cardsHint')}
          </p>

          {/* #63: when this takes effect. */}
          <p className="field-hint" data-testid="install-cards-when-hint">
            {t('install.cardsWhenHint')}
          </p>

          {cardRows.length === 0 ? (
            <p className="field-hint" data-testid="install-cards-empty">
              {t('install.cardsEmpty')}
            </p>
          ) : (
            <ul className="list" data-testid="install-cards">
              {cardRows.map((row, index) => (
                <li
                  key={`card-${index}`}
                  className="list-row"
                  style={{
                    display: 'grid',
                    gap: 'var(--space-2)',
                    gridTemplateColumns: isMobile ? '1fr' : '1fr 1fr auto',
                    alignItems: 'start',
                  }}
                >
                  <div className="field" style={{ marginBottom: 0 }}>
                    <label
                      className="field-label"
                      htmlFor={`card_heading_${index}`}
                    >
                      {t('install.cardHeading')}
                    </label>
                    <input
                      id={`card_heading_${index}`}
                      className="input"
                      type="text"
                      aria-label={`${t('install.cardHeading')} ${index + 1}`}
                      value={row.heading}
                      onChange={(e) => updateCardRow(index, { heading: e.target.value })}
                    />
                  </div>

                  <div className="field" style={{ marginBottom: 0 }}>
                    <label className="field-label" htmlFor={`card_text_${index}`}>
                      {t('install.cardText')}
                    </label>
                    <input
                      id={`card_text_${index}`}
                      className="input"
                      type="text"
                      aria-label={`${t('install.cardText')} ${index + 1}`}
                      value={row.text}
                      onChange={(e) => updateCardRow(index, { text: e.target.value })}
                    />
                  </div>

                  <button
                    type="button"
                    className="btn btn-icon"
                    aria-label={t('install.cardsRemove')}
                    title={t('install.cardsRemove')}
                    style={{ minWidth: 44, minHeight: 44 }}
                    onClick={() => handleRemoveCard(index)}
                  >
                    <Icon name="close" size={16} />
                  </button>

                  <div className="field" style={{ marginBottom: 0 }}>
                    <label className="field-label" htmlFor={`card_logo_${index}`}>
                      {t('install.cardLogo')}
                    </label>
                    <input
                      id={`card_logo_${index}`}
                      className="input"
                      type="text"
                      aria-label={`${t('install.cardLogo')} ${index + 1}`}
                      value={row.logo}
                      onChange={(e) => updateCardRow(index, { logo: e.target.value })}
                    />
                  </div>

                  <div className="field" style={{ marginBottom: 0 }}>
                    <label className="field-label" htmlFor={`card_action_${index}`}>
                      {t('install.cardAction')}
                    </label>
                    <input
                      id={`card_action_${index}`}
                      className="input"
                      type="text"
                      aria-label={`${t('install.cardAction')} ${index + 1}`}
                      value={row.action}
                      onChange={(e) => updateCardRow(index, { action: e.target.value })}
                    />
                  </div>
                </li>
              ))}
            </ul>
          )}

          <div className="page-actions" style={{ marginTop: 'var(--space-3)' }}>
            <button
              type="button"
              className="btn btn-secondary"
              data-testid="install-cards-add"
              onClick={handleAddCard}
            >
              {t('install.cardsAdd')}
            </button>
          </div>
        </section>
        {/* #40: starters */}
        <section className="card" data-testid="agent-starters-card">
          <div className="card-header">
            <h2 className="card-title">{t('install.starters')}</h2>
          </div>

          <p className="page-subtitle" style={{ marginTop: 0, marginBottom: 'var(--space-4)' }}>
            {t('install.startersHint')}
          </p>

          {/* #63: when this takes effect. */}
          <p className="field-hint" data-testid="install-starters-when-hint">
            {t('install.startersWhenHint')}
          </p>

          {starterRows.length === 0 ? (
            <p className="field-hint" data-testid="install-starters-empty">
              {t('install.startersEmpty')}
            </p>
          ) : (
            <ul className="list" data-testid="install-starters">
              {starterRows.map((row, index) => (
                <li
                  key={`starter-${index}`}
                  className="list-row"
                  style={{
                    display: 'grid',
                    gap: 'var(--space-2)',
                    gridTemplateColumns: isMobile ? '1fr' : '1fr 1fr auto',
                    alignItems: 'start',
                  }}
                >
                  <div className="field" style={{ marginBottom: 0 }}>
                    <label
                      className="field-label"
                      htmlFor={`starter_label_${index}`}
                    >
                      {t('install.starterLabel')}
                    </label>
                    <input
                      id={`starter_label_${index}`}
                      className="input"
                      type="text"
                      aria-label={`${t('install.starterLabel')} ${index + 1}`}
                      value={row.label}
                      onChange={(e) => updateStarterRow(index, { label: e.target.value })}
                    />
                  </div>

                  <div className="field" style={{ marginBottom: 0 }}>
                    <label
                      className="field-label"
                      htmlFor={`starter_action_${index}`}
                    >
                      {t('install.starterAction')}
                    </label>
                    <select
                      id={`starter_action_${index}`}
                      className="input"
                      aria-label={`${t('install.starterAction')} ${index + 1}`}
                      value={row.action}
                      onChange={(e) =>
                        updateStarterRow(index, {
                          action: e.target.value === 'link' ? 'link' : 'message',
                        })
                      }
                    >
                      <option value="message">{t('install.starterActionMessage')}</option>
                      <option value="link">{t('install.starterActionLink')}</option>
                    </select>
                  </div>

                  <button
                    type="button"
                    className="btn btn-icon"
                    aria-label={t('install.startersRemove')}
                    title={t('install.startersRemove')}
                    style={{ minWidth: 44, minHeight: 44 }}
                    onClick={() => handleRemoveStarter(index)}
                  >
                    <Icon name="close" size={16} />
                  </button>

                  <div className="field" style={{ marginBottom: 0 }}>
                    <label
                      className="field-label"
                      htmlFor={`starter_value_${index}`}
                    >
                      {t('install.starterValue')}
                    </label>
                    <input
                      id={`starter_value_${index}`}
                      className="input"
                      type="text"
                      aria-label={`${t('install.starterValue')} ${index + 1}`}
                      value={row.value}
                      onChange={(e) => updateStarterRow(index, { value: e.target.value })}
                    />
                  </div>

                  <div className="field" style={{ marginBottom: 0 }}>
                    <label
                      className="field-label"
                      htmlFor={`starter_path_${index}`}
                    >
                      {t('install.starterPath')}
                    </label>
                    <input
                      id={`starter_path_${index}`}
                      className="input"
                      type="text"
                      aria-label={`${t('install.starterPath')} ${index + 1}`}
                      placeholder={t('install.starterPathPlaceholder')}
                      value={row.path}
                      onChange={(e) => updateStarterRow(index, { path: e.target.value })}
                    />
                  </div>
                </li>
              ))}
            </ul>
          )}

          <div className="page-actions" style={{ marginTop: 'var(--space-3)' }}>
            <button
              type="button"
              className="btn btn-secondary"
              data-testid="install-starters-add"
              onClick={handleAddStarter}
            >
              {t('install.startersAdd')}
            </button>
          </div>
        </section>
        {/* #40: the server-rendered snippet + copy button */}
        <section className="card" data-testid="agent-embed-card">
          <div className="card-header">
            <h2 className="card-title">{t('labels.widgetEmbedCode')}</h2>
            <div className="page-actions">
              {/* #65: the copy control is a glyph button; its accessible name
                  and tooltip are the same locale string the text label used, so
                  no new copy was invented. */}
              <button
                type="button"
                className="btn btn-secondary btn-icon"
                data-testid="install-copy"
                onClick={handleCopyEmbedCode}
                disabled={!embedCode}
                aria-label={embedCopied ? t('install.copied') : t('install.copy')}
                title={embedCopied ? t('install.copied') : t('install.copy')}
              >
                <Icon name={embedCopied ? 'check' : 'copy'} size={16} />
              </button>
            </div>
          </div>

          <p className="page-subtitle" style={{ marginTop: 0, marginBottom: 'var(--space-4)' }}>
            {t('install.description')}
          </p>

          {publicOriginLoading ? (
            <p className="field-hint" role="status">
              {t('install.serverOriginPending')}
            </p>
          ) : null}
          {!publicOriginLoading && !publicOrigin ? (
            <p className="field-hint" role="alert">
              {t('install.serverOriginUnknown')}
            </p>
          ) : null}

          <pre
            data-testid="install-embed-code"
            style={{
              margin: 0,
              padding: 'var(--space-3)',
              background: 'var(--color-bg-tertiary)',
              border: '1px solid var(--color-border)',
              borderRadius: 'var(--radius-md)',
              fontFamily: 'var(--font-mono)',
              fontSize: 'var(--text-sm)',
              color: 'var(--color-text-secondary)',
              whiteSpace: 'pre-wrap',
              wordBreak: 'break-all',
              overflowX: 'auto',
            }}
          >
            {embedCode}
          </pre>

          {/* #40: a loopback origin is only shareable once PUBLIC_BASE_URL is set.
              A warning, never a block — the copy already happened above. */}
          {!publicOriginLoading && isLoopbackOrigin(publicOrigin) ? (
            <p
              data-testid="install-loopback-warning"
              role="status"
              className="field-hint"
              style={{ marginBottom: 0 }}
            >
              {t('install.loopbackOriginHint')}
            </p>
          ) : null}

          {embedCopyError && (
            <p role="alert" className="field-error">
              {embedCopyError}
            </p>
          )}
          {embedCopied && (
            <p role="status" aria-live="polite" className="field-hint">
              {t('install.copied')}
            </p>
          )}
        </section>
        {/* #63: outbound webhooks are neither prompt material nor install
            surface, so they get their own trailing group rather than being
            swallowed by 把机器人放到网站上. */}
        <h2 className="h2" data-testid="settings-group-outbound">
          {t('settingsGroups.outbound')}
        </h2>
        <p className="page-subtitle" style={{ marginTop: 0, marginBottom: "var(--space-4)" }}>
          {t('settingsGroups.outboundDesc')}
        </p>
        {/* #47 outbound webhooks: endpoint + signing secret, saved with the form */}
        <section className="card" data-testid="agent-webhook-card">
          <div className="card-header">
            <h2 className="card-title">{t('webhooks.title')}</h2>
          </div>

          <p className="page-subtitle" style={{ marginTop: 0, marginBottom: 'var(--space-4)' }}>
            {t('webhooks.description')}
          </p>

          <div className="field">
            <label className="field-label" htmlFor="webhook_url">
              {t('webhooks.urlLabel')}
            </label>
            <input
              id="webhook_url"
              className="input"
              type="url"
              inputMode="url"
              value={webhookUrl}
              onChange={(event) => setWebhookUrl(event.target.value)}
              placeholder={t('webhooks.urlPlaceholder')}
              maxLength={1000}
              spellCheck={false}
            />
            <p className="field-hint">{t('webhooks.urlHint')}</p>
          </div>

          <div className="field" style={{ marginBottom: 0 }}>
            <label className="field-label" htmlFor="webhook_secret">
              {t('webhooks.secretLabel')}
            </label>
            <input
              id="webhook_secret"
              className="input"
              type="password"
              autoComplete="new-password"
              value={webhookSecret}
              onChange={(event) => setWebhookSecret(event.target.value)}
              /* Masked: the stored secret never leaves the server, so the field
                 is empty until the operator types a replacement. */
              placeholder={
                webhookSecretSet ? t('webhooks.secretMasked') : t('webhooks.secretPlaceholder')
              }
              maxLength={200}
              spellCheck={false}
            />
            <p className="field-hint">
              {webhookSecretSet ? t('webhooks.secretSetHint') : t('webhooks.secretHint')}
            </p>
          </div>
        </section>
      </div>
    </AdminLayout>
  );
}
