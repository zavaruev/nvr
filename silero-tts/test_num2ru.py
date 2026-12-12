"""Краевые случаи конвертации чисел и ё: находки ревью PR про TTS.

Запуск: python3 test_num2ru.py   (нужны num2words и pymorphy3)
"""
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import num2ru
import yo_restore

failures = []


def check(name, condition, detail=""):
    if condition:
        print(f"  ok   {name}")
    else:
        print(f"  FAIL {name} {detail}")
        failures.append(name)


print("== порядковые с суффиксом ==")
out, _ = num2ru.numbers_to_words("1-й этаж")
check("1-й этаж — первый, не один-й", out.startswith("первый этаж"), out)
out, _ = num2ru.numbers_to_words("2-я камера")
check("2-я камера — вторая", "вторая камера" in out, out)

print("== телефоны ==")
out, _ = num2ru.numbers_to_words("Позвонить 89211234567")
check("сплошной номер читается по цифрам",
      "восемь девять" in out and "миллиард" not in out, out)
check("в выводе телефона цифр не осталось",
      not any(c.isdigit() for c in out), out)
out, _ = num2ru.numbers_to_words("Позвонить +7 921 123-45-67")
check("группированный номер — по цифрам с «плюс семь»",
      out.startswith("Позвонить плюс семь"), out)

print("== точечные идентификаторы ==")
out, _ = num2ru.numbers_to_words("Камера 192.168.1.1 недоступна")
check("IP произносится словами с «точка»",
      "точка" in out and not any(c.isdigit() for c in out), out)

print("== предлог только из своего клауза ==")
out, _ = num2ru.numbers_to_words("До 5 окон, 1 лампа")
check("второе число не наследует «до» первого",
      "одна лампа" in out, out)

print("== ё: «хорошо» не триггер единственного числа ==")
out, _ = yo_restore.restore_yo("Все хорошо работают")
check("люди после «хорошо» остаются «все»", out == "Все хорошо работают", out)
out, _ = yo_restore.restore_yo("Скажи еще раз — все готово?")
check("настоящее единственное число по-прежнему «всё»",
      out == "Скажи ещё раз — всё готово?", out)

print()
if failures:
    print(f"провалено: {len(failures)}")
    for name in failures:
        print(f"  - {name}")
    sys.exit(1)
print("все проверки пройдены")
