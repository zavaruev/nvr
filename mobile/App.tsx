/**
 * Мобильное приложение для сервера видеонаблюдения.
 *
 * Возможности: выбор сервера по IP-адресу, порту или DNS-имени,
 * онлайн-просмотр камер и работа с архивом записей.
 *
 * На телевизоре включается отдельный режим: сетка камер, управление
 * пультом и звук выбранной камеры. Код подключения к серверу общий,
 * различается только интерфейс.
 */

import React, { useEffect, useRef, useState } from 'react';
import { ActivityIndicator, BackHandler, StatusBar, StyleSheet, View } from 'react-native';
import { SafeAreaProvider, SafeAreaView } from 'react-native-safe-area-context';
import { AppProvider, useApp } from './src/state/AppContext';
import { SipProvider, useSip } from './src/state/SipContext';
import ServersScreen from './src/screens/ServersScreen';
import LoginScreen from './src/screens/LoginScreen';
import BlockedScreen from './src/screens/BlockedScreen';
import CamerasScreen from './src/screens/CamerasScreen';
import LiveScreen from './src/screens/LiveScreen';
import ArchiveScreen from './src/screens/ArchiveScreen';
import CameraSettingsScreen from './src/screens/CameraSettingsScreen';
import AccessScreen from './src/screens/AccessScreen';
import SecurityScreen from './src/screens/SecurityScreen';
import CallsScreen from './src/screens/CallsScreen';
import MissedCallsScreen from './src/screens/MissedCallsScreen';
import EventsScreen from './src/screens/EventsScreen';
import ErrorBoundary from './src/components/ErrorBoundary';
import SearchScreen from './src/screens/SearchScreen';
import AssistantScreen from './src/screens/AssistantScreen';
import WatchTasksScreen from './src/screens/WatchTasksScreen';
import WatchTaskHitsScreen from './src/screens/WatchTaskHitsScreen';
import CallOverlay from './src/screens/CallOverlay';
import TvApp from './src/tv/TvApp';
import { isTelevision } from './src/tv/device';
import { subscribePushOpen } from './src/net/push';
import { colors } from './src/theme';
import type { Camera } from './src/types';
import type { WatchTask } from './src/net/watch';

/**
 * Экраны приложения.
 *
 * Навигация собрана вручную, без библиотеки: экранов всего пять и переходы
 * между ними линейные. Так меньше зависимостей, а поведение кнопки «назад»
 * полностью предсказуемо.
 */
type Route =
  | { name: 'servers' }
  | { name: 'login' }
  | { name: 'cameras' }
  | { name: 'live'; camera: Camera }
  | { name: 'cameraSettings'; camera: Camera }
  | { name: 'archive'; camera?: Camera }
  | { name: 'access' }
  | { name: 'security' }
  | { name: 'calls' }
  | { name: 'missed' }
  | { name: 'search' }
  | { name: 'assistant' }
  | { name: 'watch' }
  | { name: 'watchHits'; task: WatchTask }
  | { name: 'events' };

function Router() {
  const { ready, current, token, blockedNotice, signOut } = useApp();
  const { snapshot } = useSip();
  const callOnScreen = Boolean(snapshot.call);
  const [route, setRoute] = useState<Route>({ name: 'cameras' });

  /**
   * Нажатие на уведомление о пропущенном звонке ведёт в журнал.
   *
   * Подписка живёт всё время работы приложения: уведомление могут нажать
   * в любой момент, в том числе когда открыт другой экран.
   */
  useEffect(
    () =>
      subscribePushOpen((target) => {
        if (target === 'missed') setRoute({ name: 'missed' });
        // Звонок в домофон: открываем экран звонков — человеку нужно ответить
        // или открыть дверь, а не читать журнал.
        if (target === 'calls') setRoute({ name: 'calls' });
        // Тревога детекции: открываем ленту событий. Раньше push вёл в
        // журнал пропущенных звонков, и человек искал событие в чужом
        // списке — звонков там нет.
        if (target === 'events') setRoute({ name: 'events' });
      }),
    [],
  );
  /**
   * Кнопка «назад» системы Android.
   *
   * Навигация здесь своя, а не из библиотеки, поэтому система о ней ничего не
   * знает: без обработчика «назад» на любом экране закрывала бы приложение.
   * С любого экрана возвращаем к списку камер; из списка серверов, открытого
   * с экрана входа (токена ещё нет), — обратно ко входу. Из списка камер,
   * с экрана входа и при блокировке возвращаем false: там приложение
   * закрывается, как и положено.
   */
  // Состояние читаем из ref, а подписку делаем один раз: система вызывает
  // обработчики с последнего зарегистрированного. Подписка роутера, заново
  // созданная при каждой смене экрана или вызова, оказывалась бы последней и
  // перехватывала бы «назад» раньше обработчиков самих экранов (плеер архива,
  // сканер QR).
  const backState = useRef({ current, token, blockedNotice, route, callOnScreen });
  backState.current = { current, token, blockedNotice, route, callOnScreen };
  useEffect(() => {
    const subscription = BackHandler.addEventListener('hardwareBackPress', () => {
      const state = backState.current;
      if (!state.current || state.blockedNotice) return false;
      // Экран вызова лежит поверх приложения: «назад» не должна менять экран под ним.
      if (state.callOnScreen) return true;
      if (state.route.name === 'servers' || (state.token && state.route.name !== 'cameras')) {
        setRoute({ name: 'cameras' });
        return true;
      }
      return false;
    });
    return () => subscription.remove();
  }, []);

  // Пока состояние не прочитано с диска, показывать нечего: иначе экран
  // входа мигнёт перед тем, как приложение вспомнит сохранённый токен.
  if (!ready) {
    return (
      <View style={styles.splash}>
        <ActivityIndicator color={colors.primary} size="large" />
      </View>
    );
  }

  // Сервер не выбран — начинать не с чего, показываем список серверов.
  if (!current) {
    return <ServersScreen onContinue={() => setRoute({ name: 'cameras' })} />;
  }

  // Доступ закрыт администратором — показываем только это: остальные экраны
  // всё равно ответят отказом, а их ошибки выглядели бы как поломка.
  if (blockedNotice) {
    return <BlockedScreen message={blockedNotice} onSignOut={() => void signOut()} />;
  }

  // Токена нет — нужен вход. Список серверов открыт из самого экрана входа
  // («Сменить сервер»), поэтому без токена его тоже надо показывать: иначе
  // эта ветка перехватывала бы управление, а кнопка ничего бы не делала.
  if (!token && route.name !== 'servers') {
    return (
      <LoginScreen
        onLoggedIn={() => setRoute({ name: 'cameras' })}
        onOpenServers={() => setRoute({ name: 'servers' })}
      />
    );
  }

  switch (route.name) {
    case 'servers':
      return <ServersScreen onContinue={() => setRoute({ name: 'cameras' })} />;

    case 'live':
      return (
        <LiveScreen
          camera={route.camera}
          onBack={() => setRoute({ name: 'cameras' })}
          onOpenSettings={() => setRoute({ name: 'cameraSettings', camera: route.camera })}
        />
      );

    case 'cameraSettings':
      // После сохранения настроек возвращаемся в просмотр этой же камеры:
      // человек настроил её, чтобы смотреть, а не чтобы закончить настройку.
      return (
        <CameraSettingsScreen
          camera={route.camera}
          onBack={() => setRoute({ name: 'live', camera: route.camera })}
        />
      );

    case 'archive':
      return (
        <ArchiveScreen
          camera={route.camera}
          onBack={() => setRoute({ name: 'cameras' })}
        />
      );

    case 'access':
      return <AccessScreen onBack={() => setRoute({ name: 'cameras' })} />;
    case 'security':
      return <SecurityScreen onBack={() => setRoute({ name: 'cameras' })} />;

    case 'calls':
      return <CallsScreen onBack={() => setRoute({ name: 'cameras' })} />;

    case 'missed':
      return <MissedCallsScreen onBack={() => setRoute({ name: 'cameras' })} />;

    case 'events':
      // Ошибка отрисовки внутри экрана не должна оставлять человека перед
      // пустым серым полем: ErrorBoundary покажет причину и кнопку возврата.
      return (
        <ErrorBoundary onReset={() => setRoute({ name: 'cameras' })}>
          <EventsScreen onBack={() => setRoute({ name: 'cameras' })} />
        </ErrorBoundary>
      );

    case 'search':
      // Поиск по архиву: слова, смысл, лица и номера. Отдельный экран,
      // а не поле в архиве: ответ — это кадры событий, а не список файлов.
      return <SearchScreen onBack={() => setRoute({ name: 'cameras' })} />;

    case 'assistant':
      // Разговор с системой: тот же помощник, что в Telegram, но внутри
      // приложения — с озвучкой ответа и показом присланных файлов.
      return <AssistantScreen onBack={() => setRoute({ name: 'cameras' })} />;

    case 'watch':
      // Наблюдение: задачи, поставленные словами. Создаются в помощнике,
      // а здесь их видно и можно выключить или удалить.
      return (
        <WatchTasksScreen
          onBack={() => setRoute({ name: 'cameras' })}
          onOpenHits={(task) => setRoute({ name: 'watchHits', task })}
        />
      );

    case 'watchHits':
      // История срабатываний: проверка, что задача ловит именно то, что
      // нужно, а не похожие номера и случайных людей.
      return (
        <WatchTaskHitsScreen
          task={route.task}
          onBack={() => setRoute({ name: 'watch' })}
        />
      );

    case 'cameras':
    default:
      return (
        <CamerasScreen
          onOpenCamera={(camera) => setRoute({ name: 'live', camera })}
          onOpenArchive={() => setRoute({ name: 'archive' })}
          onOpenAccess={() => setRoute({ name: 'access' })}
          onOpenSecurity={() => setRoute({ name: 'security' })}
          onOpenCalls={() => setRoute({ name: 'calls' })}
          onOpenMissed={() => setRoute({ name: 'missed' })}
          onOpenEvents={() => setRoute({ name: 'events' })}
          onOpenSearch={() => setRoute({ name: 'search' })}
          onOpenAssistant={() => setRoute({ name: 'assistant' })}
          onOpenWatch={() => setRoute({ name: 'watch' })}
          onOpenServers={() => setRoute({ name: 'servers' })}
        />
      );
  }
}

/**
 * Выбирает интерфейс по типу устройства.
 *
 * Проверка асинхронная, поэтому до её завершения показываем заставку.
 * Показывать сразу телефонный интерфейс нельзя: на телевизоре он
 * бесполезен без касаний, и пользователь успел бы увидеть нерабочий экран.
 *
 * Вход и выбор сервера общие для обоих режимов: подключение одинаковое,
 * а экран входа удобен и на телевизоре.
 */
function Root() {
  const { ready, current, token } = useApp();
  const [television, setTelevision] = useState<boolean | null>(null);

  useEffect(() => {
    let cancelled = false;
    isTelevision().then((value) => {
      if (!cancelled) setTelevision(value);
    });
    return () => {
      cancelled = true;
    };
  }, []);

  if (television === null) {
    return (
      <View style={styles.splash}>
        <ActivityIndicator color={colors.primary} size="large" />
      </View>
    );
  }

  // Пока не выбран сервер и нет токена, телевизионный режим показывать
  // нечем: сетка камер пуста. Поэтому сначала общий путь подключения.
  const needsConnection = !ready || !current || !token;

  if (television && !needsConnection) {
    return <TvApp />;
  }

  return <Router />;
}

export default function App() {
  return (
    <SafeAreaProvider>
      <StatusBar barStyle="light-content" backgroundColor={colors.background} />
      <AppProvider>
        {/* Телефония внутри состояния приложения: линия привязана к учётной
            записи, а входящий вызов должен переживать переходы между экранами. */}
        <SipProvider>
          <SafeAreaView style={styles.safe} edges={['top', 'bottom']}>
            <Root />
            {/* Экран звонка поверх всего: вызов приходит в любой момент. */}
            <CallOverlay />
          </SafeAreaView>
        </SipProvider>
      </AppProvider>
    </SafeAreaProvider>
  );
}

const styles = StyleSheet.create({
  safe: { flex: 1, backgroundColor: colors.background },
  splash: {
    flex: 1,
    alignItems: 'center',
    justifyContent: 'center',
    backgroundColor: colors.background,
  },
});
