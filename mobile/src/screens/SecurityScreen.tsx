import React, { useCallback, useEffect, useState } from 'react';
import {
  ActivityIndicator,
  Alert,
  FlatList,
  Pressable,
  RefreshControl,
  StyleSheet,
  Text,
  TextInput,
  View,
} from 'react-native';
import { useTranslation } from 'react-i18next';
import { dateLocale } from '../i18n';
import { useApp } from '../state/AppContext';
import { describeNetworkError } from '../net/api';
import { colors, radius, spacing } from '../theme';
import type { SecurityLogItem, SecurityModeInfo, SecurityOverview } from '../types';

/**
 * Охрана с телефона: поставить и снять, посмотреть, кто и когда это делал.
 *
 * Зачем отдельный экран, а не переключатель в списке камер. Охрана — это
 * состояние объекта, а не настройка камеры: снять её нужно быстро и точно,
 * а не листая камеры в поисках нужной. Здесь же рядом журнал: «кто снял
 * вчера вечером» — вопрос, который задают сразу после «почему не сработало».
 *
 * Переключение подтверждается. Кнопка на телефоне нажимается случайно
 * (в кармане, при передаче аппарата), а цена ошибки — объект без охраны
 * на всю ночь.
 */
export default function SecurityScreen({ onBack }: { onBack: () => void }) {
  const { t } = useTranslation();
  const { client } = useApp();
  const [overview, setOverview] = useState<SecurityOverview | null>(null);
  const [log, setLog] = useState<SecurityLogItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [reason, setReason] = useState('');
  const [error, setError] = useState<string | null>(null);

  const load = useCallback(async () => {
    if (!client) return;
    setLoading(true);
    try {
      const [state, items] = await Promise.all([
        client.getSecurityOverview(),
        // Журнал без охраны полезен и сам по себе: по нему видно, что
        // режим меняли, даже если сейчас запрос состояния не прошёл.
        client.listSecurityLog(30).catch(() => [] as SecurityLogItem[]),
      ]);
      setOverview(state);
      setLog(items);
      setError(null);
    } catch (err) {
      setError(describeNetworkError(err));
    } finally {
      setLoading(false);
    }
  }, [client]);

  useEffect(() => {
    void load();
  }, [load]);

  /**
   * Переключает режим после подтверждения.
   *
   * Причина берётся из поля на экране: набирать её в диалоге неудобно,
   * а без причины журнал через месяц отвечает только «кто», но не «зачем».
   */
  const switchMode = useCallback(
    (mode: SecurityModeInfo) => {
      if (!client || busy) return;
      Alert.alert(
        t('security.confirmTitle', { mode: mode.name }),
        t('security.confirmText'),
        [
          { text: t('security.cancel'), style: 'cancel' },
          {
            text: t('security.confirm'),
            style: 'destructive',
            onPress: async () => {
              setBusy(true);
              try {
                const state = await client.setSecurityMode(mode.code, reason.trim());
                setOverview(state);
                setReason('');
                setLog(await client.listSecurityLog(30).catch(() => [] as SecurityLogItem[]));
                setError(null);
              } catch (err) {
                Alert.alert(t('security.failed'), describeNetworkError(err));
              } finally {
                setBusy(false);
              }
            },
          },
        ],
      );
    },
    [busy, client, reason, t],
  );

  if (!client) {
    return (
      <View style={styles.container}>
        <View style={styles.header}>
          <Text style={styles.title}>{t('security.title')}</Text>
          <Pressable style={styles.headerButton} onPress={onBack}>
            <Text style={styles.headerButtonText}>{t('security.back')}</Text>
          </Pressable>
        </View>
        <Text style={styles.empty}>{t('security.noClient')}</Text>
      </View>
    );
  }

  const current = overview?.modes.find((m) => m.code === overview.state.mode_code);
  const armed = overview?.armed_camera_ids.length ?? 0;

  return (
    <View style={styles.container}>
      <View style={styles.header}>
        <Text style={styles.title}>{t('security.title')}</Text>
        <Pressable style={styles.headerButton} onPress={onBack}>
          <Text style={styles.headerButtonText}>{t('security.back')}</Text>
        </Pressable>
      </View>

      {loading && !overview ? (
        <View style={styles.center}>
          <ActivityIndicator color={colors.primary} />
        </View>
      ) : (
        <FlatList
          data={log}
          keyExtractor={(item) => String(item.id)}
          refreshControl={<RefreshControl refreshing={loading} onRefresh={load} />}
          ListEmptyComponent={
            <Text style={styles.empty}>
              {error ?? t('security.logEmpty')}
            </Text>
          }
          ListHeaderComponent={
            <View>
              {error ? <Text style={styles.error}>{error}</Text> : null}

              {/* Текущее состояние: главное, что видно с первого взгляда. */}
              <View style={[styles.card, current?.level === 'alarm' && styles.cardAlarm]}>
                <View style={styles.stateRow}>
                  <Text style={styles.stateName}>
                    {current?.name ?? overview?.state.mode_code ?? '—'}
                  </Text>
                  <Text style={styles.stateArmed}>
                    {t('security.armedCameras', { count: armed })}
                  </Text>
                </View>
                {overview?.state.changed_at ? (
                  <Text style={styles.meta}>
                    {t('security.changed', {
                      when: formatTime(overview.state.changed_at),
                      by: authorName(overview.state.changed_by, '' , t),
                    })}
                    {overview.state.reason ? ` · ${overview.state.reason}` : ''}
                  </Text>
                ) : null}
              </View>

              <TextInput
                style={styles.reasonInput}
                value={reason}
                onChangeText={setReason}
                placeholder={t('security.reasonPlaceholder')}
                placeholderTextColor={colors.textMuted}
                maxLength={200}
              />

              {/* Режимы: кнопки строятся из того, что отдал сервер —
                  пресеты объекта появляются сами, без правки приложения. */}
              <View style={styles.modes}>
                {(overview?.modes ?? []).map((mode) => {
                  const active = mode.code === overview?.state.mode_code;
                  return (
                    <Pressable
                      key={mode.code}
                      disabled={busy || active}
                      onPress={() => switchMode(mode)}
                      style={[
                        styles.modeButton,
                        active && styles.modeButtonActive,
                        (busy || active) && styles.disabled,
                      ]}
                    >
                      <Text style={styles.modeButtonText}>{mode.name}</Text>
                    </Pressable>
                  );
                })}
              </View>

              <Text style={styles.sectionTitle}>{t('security.logTitle')}</Text>
            </View>
          }
          renderItem={({ item }) => (
            <View style={styles.logRow}>
              <Text style={styles.logTime}>{formatTime(item.changed_at)}</Text>
              <View style={styles.logBody}>
                <Text style={styles.logMode}>
                  {modeName(item.previous, overview) || item.previous || '—'} →{' '}
                  {modeName(item.mode_code, overview) || item.mode_code}
                </Text>
                <Text style={styles.logMeta} numberOfLines={2}>
                  {authorName(item.changed_by, item.changed_by_name, t)}
                  {item.reason ? ` · ${item.reason}` : ''}
                </Text>
              </View>
            </View>
          )}
        />
      )}
    </View>
  );
}

/** Название режима по коду: в журнале лежит код, а не подпись. */
function modeName(code: string, overview: SecurityOverview | null): string {
  if (!code) return '';
  return overview?.modes.find((m) => m.code === code)?.name ?? code;
}

/**
 * Кто переключил.
 *
 * Сервер отдаёт «user:<uuid>», имя в отдельном поле, а расписание и система
 * пишут просто строкой. Показываем имя, если оно есть: идентификатор
 * пользователя человеку ничего не говорит.
 */
function authorName(changedBy: string, name: string | undefined, t: (key: string) => string): string {
  if (name) return name;
  if (changedBy === 'schedule') return t('security.bySchedule');
  if (!changedBy) return '—';
  if (changedBy.startsWith('user:')) return t('security.byUser');
  return changedBy;
}

/** Время в виде ЧЧ:ММ (с датой, если это не сегодня). */
function formatTime(timestamp: string): string {
  const date = new Date(timestamp);
  if (Number.isNaN(date.getTime())) return '—';
  const time = date.toLocaleTimeString(dateLocale(), { hour: '2-digit', minute: '2-digit' });
  const today = new Date();
  const sameDay =
    date.getDate() === today.getDate() &&
    date.getMonth() === today.getMonth() &&
    date.getFullYear() === today.getFullYear();
  return sameDay
    ? time
    : `${date.toLocaleDateString(dateLocale(), { day: '2-digit', month: '2-digit' })} ${time}`;
}

const styles = StyleSheet.create({
  container: { flex: 1, backgroundColor: colors.background },
  header: {
    flexDirection: 'row',
    alignItems: 'center',
    justifyContent: 'space-between',
    padding: spacing.lg,
    paddingBottom: spacing.sm,
  },
  title: { fontSize: 22, fontWeight: '700', color: colors.text },
  headerButton: {
    borderWidth: 1,
    borderColor: colors.border,
    borderRadius: radius.md,
    paddingHorizontal: spacing.md,
    paddingVertical: spacing.sm,
  },
  headerButtonText: { color: colors.text, fontSize: 13 },

  center: { flex: 1, alignItems: 'center', justifyContent: 'center' },
  empty: { color: colors.textMuted, padding: spacing.lg, textAlign: 'center' },
  error: { color: colors.warning, paddingHorizontal: spacing.lg, paddingTop: spacing.sm },

  card: {
    margin: spacing.lg,
    marginBottom: 0,
    padding: spacing.md,
    backgroundColor: colors.surface,
    borderWidth: 1,
    borderColor: colors.border,
    borderLeftWidth: 4,
    borderLeftColor: colors.success,
    borderRadius: radius.md,
  },
  // Тревожный уровень виден сразу: рамка красная, как в веб-интерфейсе.
  cardAlarm: { borderLeftColor: colors.warning },
  stateRow: { flexDirection: 'row', alignItems: 'baseline', justifyContent: 'space-between' },
  stateName: { color: colors.text, fontSize: 18, fontWeight: '700' },
  stateArmed: { color: colors.textSecondary, fontSize: 12 },
  meta: { color: colors.textSecondary, fontSize: 12, marginTop: spacing.sm },

  reasonInput: {
    marginHorizontal: spacing.lg,
    marginTop: spacing.md,
    borderWidth: 1,
    borderColor: colors.border,
    borderRadius: radius.md,
    paddingHorizontal: spacing.md,
    paddingVertical: spacing.sm,
    color: colors.text,
    fontSize: 14,
  },

  modes: {
    flexDirection: 'row',
    flexWrap: 'wrap',
    gap: spacing.sm,
    paddingHorizontal: spacing.lg,
    paddingTop: spacing.md,
  },
  modeButton: {
    borderWidth: 1,
    borderColor: colors.primary,
    borderRadius: radius.md,
    paddingHorizontal: spacing.lg,
    paddingVertical: spacing.md,
  },
  modeButtonActive: { borderColor: colors.border, backgroundColor: colors.surface },
  modeButtonText: { color: colors.text, fontSize: 15, fontWeight: '600' },
  disabled: { opacity: 0.5 },

  sectionTitle: {
    color: colors.textSecondary,
    fontSize: 13,
    textTransform: 'uppercase',
    letterSpacing: 0.4,
    paddingHorizontal: spacing.lg,
    paddingTop: spacing.lg,
    paddingBottom: spacing.sm,
  },
  logRow: {
    flexDirection: 'row',
    gap: spacing.md,
    paddingHorizontal: spacing.lg,
    paddingVertical: spacing.sm,
    borderBottomWidth: 1,
    borderBottomColor: colors.border,
  },
  logTime: { color: colors.textSecondary, fontSize: 13, width: 70 },
  logBody: { flex: 1 },
  logMode: { color: colors.text, fontSize: 14, fontWeight: '500' },
  logMeta: { color: colors.textMuted, fontSize: 12, marginTop: 2 },
});
