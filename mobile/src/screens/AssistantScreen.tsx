import React, { useCallback, useRef, useState } from 'react';
import {
  ActivityIndicator,
  FlatList,
  Image,
  KeyboardAvoidingView,
  PermissionsAndroid,
  Platform,
  Pressable,
  StyleSheet,
  Text,
  TextInput,
  View,
} from 'react-native';
import Video from 'react-native-video';
import AudioRecorderPlayer, {
  AudioEncoderAndroidType,
  AudioSourceAndroidType,
  AVEncodingOption,
} from 'react-native-audio-recorder-player';
import { useTranslation } from 'react-i18next';

import { useApp } from '../state/AppContext';
import { describeNetworkError } from '../net/api';
import type {
  AssistantAnswer,
  AssistantMedia,
  WatchProposal,
} from '../net/assistant';
import { mediaUrl, speechUrl } from '../net/assistant';
import { colors, radius, spacing } from '../theme';

/** Сообщение ленты. */
interface Message {
  id: string;
  mine: boolean;
  text: string;
  media?: AssistantMedia;
  /** Разобранная задача наблюдения: показывается карточкой подтверждения. */
  proposal?: WatchProposal;
  /** Ошибка отправки: показываем в ленте, а не всплывающим окном. */
  failed?: boolean;
}

/**
 * Экран «Помощник»: разговор с системой.
 *
 * Тот же разговор, что в Telegram, но внутри приложения: вопрос, ответ,
 * озвучка ответа и файл с камеры. Логика ответа живёт на сервере — здесь
 * только ввод и показ, поэтому ответы в мессенджере и в приложении не
 * расходятся.
 *
 * История хранится в состоянии экрана: она нужна, чтобы видеть цепочку
 * «спросил — ответил», а не как архив переписки. Перезапуск приложения её
 * очищает — сервер переписку не ведёт намеренно.
 */
export default function AssistantScreen({ onBack }: { onBack: () => void }) {
  const { t } = useTranslation();
  const { client, baseUrl, token } = useApp();

  const [messages, setMessages] = useState<Message[]>([]);
  const [draft, setDraft] = useState('');
  const [sending, setSending] = useState(false);
  // Запись голосового вопроса. Кнопка одна: нажал — говорит, нажал ещё
  // раз — отправил. Удержание на телефоне в перчатке срабатывает хуже.
  const recorder = useRef(new AudioRecorderPlayer()).current;
  const [recording, setRecording] = useState(false);
  const [recordSecs, setRecordSecs] = useState(0);
  // Текст, который сейчас озвучивается: у каждого ответа своя кнопка.
  const [speaking, setSpeaking] = useState<string | null>(null);
  const listRef = useRef<FlatList<Message>>(null);

  const scrollToEnd = useCallback(() => {
    // Лента растёт вниз: после ответа прокручиваем, иначе человек не
    // увидит, что пришло.
    requestAnimationFrame(() => listRef.current?.scrollToEnd({ animated: true }));
  }, []);

  const send = useCallback(async () => {
    const text = draft.trim();
    if (!text || sending || !client) return;

    const mine: Message = { id: `u-${Date.now()}`, mine: true, text };
    setMessages((prev) => [...prev, mine]);
    setDraft('');
    setSending(true);
    scrollToEnd();

    try {
      const answer: AssistantAnswer = await client.askAssistant(text);
      setMessages((prev) => [
        ...prev,
        {
          id: `a-${Date.now()}`,
          mine: false,
          text: answer.text,
          media: answer.media,
          proposal: answer.proposal,
        },
      ]);
    } catch (e) {
      const reason = describeNetworkError(e);
      setMessages((prev) => [
        ...prev,
        { id: `e-${Date.now()}`, mine: false, text: reason, failed: true },
      ]);
    } finally {
      setSending(false);
      scrollToEnd();
    }
  }, [client, draft, scrollToEnd, sending]);

  /** Начинает запись вопроса. */
  const startRecording = useCallback(async () => {
    try {
      if (Platform.OS === 'android') {
        const granted = await PermissionsAndroid.request(
          PermissionsAndroid.PERMISSIONS.RECORD_AUDIO,
        );
        if (granted !== PermissionsAndroid.RESULTS.GRANTED) {
          setMessages((prev) => [
            ...prev,
            {
              id: `e-${Date.now()}`,
              mine: false,
              text: t('assistant.micDenied'),
              failed: true,
            },
          ]);
          return;
        }
      }

      // Путь не указываем: библиотека пишет в кэш приложения, а имя
      // делает уникальным сама. Нам нужен только готовый uri.
      await recorder.startRecorder(undefined, {
        AudioEncoderAndroid: AudioEncoderAndroidType.AAC,
        AudioSourceAndroid: AudioSourceAndroidType.MIC,
        AVEncodingOption: AVEncodingOption.aac,
      } as never);

      setRecording(true);
      setRecordSecs(0);
      recorder.addRecordBackListener((e) => {
        setRecordSecs(Math.floor(e.currentPosition / 1000));
      });
    } catch {
      setMessages((prev) => [
        ...prev,
        {
          id: `e-${Date.now()}`,
          mine: false,
          text: t('assistant.micFailed'),
          failed: true,
        },
      ]);
    }
  }, [recorder, t]);

  /** Останавливает запись и отправляет вопрос. */
  const stopRecording = useCallback(async () => {
    if (!client) return;
    setRecording(false);
    recorder.removeRecordBackListener();

    let uri = '';
    try {
      uri = await recorder.stopRecorder();
    } catch {
      return;
    }
    if (!uri) return;

    const mine: Message = {
      id: `u-${Date.now()}`,
      mine: true,
      text: t('assistant.voiceQuestion'),
    };
    setMessages((prev) => [...prev, mine]);
    setSending(true);
    scrollToEnd();

    try {
      const answer = await client.askAssistantVoice(uri);
      // Расшифровку показываем отдельным сообщением: человек видит, что
      // его услышали правильно, и понимает странный ответ.
      setMessages((prev) => [
        ...prev,
        { id: `t-${Date.now()}`, mine: true, text: `🎤 ${answer.transcript}` },
        {
          id: `a-${Date.now()}`,
          mine: false,
          text: answer.text,
          media: answer.media,
          proposal: answer.proposal,
        },
      ]);
    } catch (e) {
      setMessages((prev) => [
        ...prev,
        {
          id: `e-${Date.now()}`,
          mine: false,
          text: describeNetworkError(e),
          failed: true,
        },
      ]);
    } finally {
      setSending(false);
      scrollToEnd();
    }
  }, [client, recorder, scrollToEnd, t]);

  const renderItem = ({ item }: { item: Message }) => (
    <View
      style={[
        styles.bubble,
        item.mine ? styles.bubbleMine : styles.bubbleOther,
        item.failed && styles.bubbleFailed,
      ]}
    >
      <Text style={styles.bubbleText}>{item.text}</Text>

      {item.media && (
        <MediaView
          baseUrl={baseUrl}
          token={token}
          media={item.media}
        />
      )}

      {item.proposal && <ProposalCard proposal={item.proposal} />}

      {!item.mine && !item.failed && item.text.length > 0 && (
        <Pressable
          style={styles.speakButton}
          onPress={() => setSpeaking(speechUrl(baseUrl, item.text))}
        >
          <Text style={styles.speakButtonText}>{t('assistant.listen')}</Text>
        </Pressable>
      )}
    </View>
  );

  return (
    <KeyboardAvoidingView
      style={styles.container}
      behavior={Platform.OS === 'ios' ? 'padding' : undefined}
    >
      <View style={styles.header}>
        <Pressable style={styles.back} onPress={onBack}>
          <Text style={styles.backText}>‹</Text>
        </Pressable>
        <View style={{ flex: 1 }}>
          <Text style={styles.title}>{t('assistant.title')}</Text>
          <Text style={styles.subtitle}>{t('assistant.subtitle')}</Text>
        </View>
      </View>

      {messages.length === 0 ? (
        <View style={styles.empty}>
          <Text style={styles.emptyTitle}>{t('assistant.emptyTitle')}</Text>
          {[
            t('assistant.example1'),
            t('assistant.example2'),
            t('assistant.example3'),
          ].map((example) => (
            <Pressable
              key={example}
              style={styles.example}
              onPress={() => setDraft(example)}
            >
              <Text style={styles.exampleText}>{example}</Text>
            </Pressable>
          ))}
        </View>
      ) : (
        <FlatList
          ref={listRef}
          data={messages}
          keyExtractor={(m) => m.id}
          renderItem={renderItem}
          contentContainerStyle={styles.list}
          onContentSizeChange={scrollToEnd}
        />
      )}

      <View style={styles.inputRow}>
        {/* Запись голосом: один тап — говорить, второй — отправить. */}
        <Pressable
          style={[styles.mic, recording && styles.micActive]}
          onPress={() => (recording ? void stopRecording() : void startRecording())}
          disabled={sending}
        >
          <Text style={styles.micText}>
            {recording
              ? `${Math.floor(recordSecs / 60)}:${String(recordSecs % 60).padStart(2, '0')}`
              : '🎤'}
          </Text>
        </Pressable>

        <TextInput
          style={styles.input}
          value={draft}
          onChangeText={setDraft}
          placeholder={t('assistant.placeholder')}
          placeholderTextColor={colors.textSecondary}
          multiline
          // Подсказки ввода: можно надиктовать вопрос клавиатурой, ничего
          // не нажимая в приложении.
          returnKeyType="send"
          onSubmitEditing={() => void send()}
        />
        <Pressable
          style={[styles.send, (!draft.trim() || sending) && styles.sendDisabled]}
          onPress={() => void send()}
          disabled={!draft.trim() || sending}
        >
          {sending ? (
            <ActivityIndicator color={colors.background} size="small" />
          ) : (
            <Text style={styles.sendText}>{t('assistant.send')}</Text>
          )}
        </Pressable>
      </View>

      {/* Озвучка ответа: один плеер на экран, источник меняется по нажатию. */}
      {speaking && (
        <Video
          source={{ uri: speaking, headers: { Authorization: `Bearer ${token}` } }}
          style={styles.hiddenAudio}
          onEnd={() => setSpeaking(null)}
          onError={() => setSpeaking(null)}
          playInBackground={false}
        />
      )}
    </KeyboardAvoidingView>
  );
}

/** Показ присланного файла: изображение или плеер. */
function MediaView({
  baseUrl,
  token,
  media,
}: {
  baseUrl: string;
  token: string | null;
  media: AssistantMedia;
}) {
  const uri = mediaUrl(baseUrl, media);
  if (!uri) return null;

  // Живой кадр приходит data URL прямо в ответе: заголовок авторизации к
  // такому адресу не нужен, а лишний заголовок к data: ломает загрузку.
  const source = uri.startsWith('data:')
    ? { uri }
    : { uri, headers: { Authorization: `Bearer ${token}` } };

  if (media.kind === 'photo') {
    return <Image source={source} style={styles.media} resizeMode="cover" />;
  }
  return (
    <Video
      source={source}
      style={styles.media}
      controls
      resizeMode="contain"
    />
  );
}

/**
 * Карточка задачи наблюдения.
 *
 * Показывает разбор фразы до записи и спрашивает согласие: «сообщи, когда
 * увидишь номер 132» может быть понято неверно, и создавать подписку без
 * подтверждения нельзя. Состояние живёт в карточке — после создания или
 * отмены кнопки исчезают.
 */
function ProposalCard({ proposal }: { proposal: WatchProposal }) {
  const { t } = useTranslation();
  const { client } = useApp();
  const [state, setState] = useState<
    'idle' | 'busy' | 'done' | 'error' | 'cancelled'
  >('idle');

  if (state === 'cancelled') {
    return null;
  }

  const create = async () => {
    if (!client || state === 'busy') return;
    setState('busy');
    try {
      await client.createWatchTask(proposal);
      setState('done');
    } catch {
      setState('error');
    }
  };

  return (
    <View style={styles.proposal}>
      <Text style={styles.proposalTitle}>{t('assistant.watchTitle')}</Text>
      <Text style={styles.proposalSummary}>{proposal.summary}</Text>
      {state === 'done' ? (
        <Text style={styles.proposalDone}>{t('assistant.watchCreated')}</Text>
      ) : (
        <>
          {state === 'error' && (
            <Text style={styles.proposalError}>{t('assistant.watchFailed')}</Text>
          )}
          <View style={styles.proposalRow}>
            <Pressable
              style={[
                styles.proposalButton,
                state === 'busy' && styles.proposalButtonDisabled,
              ]}
              onPress={() => void create()}
              disabled={state === 'busy'}
            >
              {state === 'busy' ? (
                <ActivityIndicator color={colors.background} size="small" />
              ) : (
                <Text style={styles.proposalButtonText}>
                  {t('assistant.watchCreate')}
                </Text>
              )}
            </Pressable>
            <Pressable
              style={styles.proposalCancel}
              onPress={() => setState('cancelled')}
              disabled={state === 'busy'}
            >
              <Text style={styles.proposalCancelText}>
                {t('assistant.watchCancel')}
              </Text>
            </Pressable>
          </View>
        </>
      )}
    </View>
  );
}

const styles = StyleSheet.create({
  container: { flex: 1, backgroundColor: colors.background },
  header: {
    flexDirection: 'row',
    alignItems: 'center',
    paddingHorizontal: spacing.md,
    paddingTop: spacing.md,
    paddingBottom: spacing.sm,
  },
  back: { paddingRight: spacing.md },
  backText: { color: colors.primary, fontSize: 22 },
  title: { color: colors.text, fontSize: 20, fontWeight: '600' },
  subtitle: { color: colors.textSecondary, fontSize: 12, marginTop: 2 },
  list: { padding: spacing.md, gap: spacing.sm },
  bubble: {
    maxWidth: '92%',
    padding: spacing.md,
    borderRadius: radius.md,
    marginBottom: spacing.sm,
  },
  bubbleMine: {
    alignSelf: 'flex-end',
    backgroundColor: colors.surface,
    borderWidth: 1,
    borderColor: colors.border,
  },
  bubbleOther: { alignSelf: 'flex-start', backgroundColor: colors.surface },
  bubbleFailed: { borderWidth: 1, borderColor: '#c0392b' },
  bubbleText: { color: colors.text, fontSize: 15, lineHeight: 21 },
  speakButton: { marginTop: spacing.sm, alignSelf: 'flex-start' },
  speakButtonText: { color: colors.primary, fontSize: 13 },
  media: {
    width: 240,
    height: 160,
    borderRadius: radius.md,
    marginTop: spacing.sm,
    backgroundColor: '#000',
  },
  empty: { flex: 1, padding: spacing.lg, justifyContent: 'center' },
  emptyTitle: {
    color: colors.text,
    fontSize: 16,
    fontWeight: '600',
    marginBottom: spacing.md,
  },
  example: {
    backgroundColor: colors.surface,
    borderRadius: radius.md,
    borderWidth: 1,
    borderColor: colors.border,
    padding: spacing.md,
    marginBottom: spacing.sm,
  },
  exampleText: { color: colors.text, fontSize: 14 },
  inputRow: {
    flexDirection: 'row',
    alignItems: 'flex-end',
    padding: spacing.md,
    gap: spacing.sm,
    borderTopWidth: 1,
    borderTopColor: colors.border,
  },
  input: {
    flex: 1,
    maxHeight: 120,
    color: colors.text,
    backgroundColor: colors.surface,
    borderRadius: radius.md,
    borderWidth: 1,
    borderColor: colors.border,
    paddingHorizontal: spacing.md,
    paddingVertical: spacing.sm,
    fontSize: 15,
  },
  send: {
    backgroundColor: colors.primary,
    borderRadius: radius.md,
    paddingHorizontal: spacing.md,
    paddingVertical: spacing.md,
  },
  mic: {
    backgroundColor: colors.surface,
    borderRadius: radius.md,
    borderWidth: 1,
    borderColor: colors.border,
    paddingHorizontal: spacing.md,
    paddingVertical: spacing.md,
  },
  micActive: { backgroundColor: '#c0392b', borderColor: '#c0392b' },
  micText: { color: colors.text, fontSize: 15 },
  sendDisabled: { opacity: 0.5 },
  sendText: { color: colors.background, fontSize: 14, fontWeight: '600' },
  hiddenAudio: { width: 0, height: 0 },
  proposal: {
    marginTop: spacing.sm,
    padding: spacing.md,
    borderRadius: radius.md,
    borderWidth: 1,
    borderColor: colors.primary,
    backgroundColor: colors.background,
    gap: spacing.sm,
  },
  proposalTitle: { color: colors.primary, fontSize: 13, fontWeight: '600' },
  proposalSummary: { color: colors.text, fontSize: 14, lineHeight: 20 },
  proposalRow: { flexDirection: 'row', alignItems: 'center', gap: spacing.md },
  proposalButton: {
    backgroundColor: colors.primary,
    borderRadius: radius.md,
    paddingHorizontal: spacing.md,
    paddingVertical: spacing.sm,
  },
  proposalButtonDisabled: { opacity: 0.5 },
  proposalButtonText: {
    color: colors.background,
    fontSize: 14,
    fontWeight: '600',
  },
  proposalCancel: { paddingHorizontal: spacing.sm, paddingVertical: spacing.sm },
  proposalCancelText: { color: colors.textSecondary, fontSize: 14 },
  proposalDone: { color: colors.primary, fontSize: 14 },
  proposalError: { color: '#c0392b', fontSize: 13 },
});
