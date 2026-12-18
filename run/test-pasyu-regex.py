import re

# approximation of the quasar regex: \p{Z} ~ \s (unicode ws), \p{P} ~ \W punctuation, \z -> \Z
pat = re.compile(r'(?:^|[\s\W])(?:пас[ею]|пацю|пасею|passio|passeo|pasio)(?:[\s\W]|\Z)', re.U)

tests = [
    ("Скажи пасю пусть расскажет сказку на ночь", True),   # the failed phrase
    ("Скажи пацю пусть расскажет сказку", True),
    ("Скажи пасею анекдот", True),
    ("Скажи пасе привет", True),                            # old behaviour kept
    ("Скажи passio расскажи пожалуйста можно ли сделать приложение android", True),  # ASR wrote latin
    ("Скажи passeo анекдот", True),
    ("спроси pasio про погоду", True),
    ("выведи пасюков из дома", False),                      # no false positive on пасюк
    ("пацюк пришёл", False),
    ("my passion is music", False),                         # passio inside passion — no match
    ("какая погода", False),
]
for text, want in tests:
    got = bool(pat.search(text))
    print(("OK " if got == want else "FAIL"), repr(text), "->", got)
