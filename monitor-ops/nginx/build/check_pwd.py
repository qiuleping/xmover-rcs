import bcrypt

HASH = '$2a$10$xAcT5CehzaeasnBCILDmNeS0hIHxii6EMvvMfA8GYdaWg2ikWoUCu'
base = ['zl', 'admin', 'root', 'test', 'user', 'ep', 'qiu', 'qiuleping', 'nuaa', '123', '1234', '12345',
        '123456', '1234567', '12345678', '123456789', '000000', '888888', '666666', 'password', 'passwd',
        'zl123', 'zl2025', 'zl2024', 'zl123456', 'admin123', 'admin888', 'ep123', 'ep@123', 'ep-ep',
        'Epoch', 'EP', 'ZhengLin', 'zhenglin', 'zhulin', 'lin123', 'q123', 'q123456', 'qiuleping123',
        'qiu123', 'qiuleping@ep-ep.com', 'zl@ep', 'zl@ep-ep.com', 'a123456', '1qaz2wsx', 'Aa123456',
        'Qq123456', 'P@ssw0rd', 'Passw0rd', 'abc123', 'aaa111', '88888888', '666888', '1314', '520520',
        'Wuhan', 'wuhan', 'Ningbo', 'ningbo', 'Zhejiang', 'Robot123', 'xmover', 'wms123', 'rcs123']
cands = set(base)
for a in ['zl', 'admin', 'ep', 'qiu', '123', 'abc', 'aaa', '888', '666', '1q2w3e', 'Qwer1234', 'Asdf1234',
          'Zxcv1234', 'admin@123', 'Ep@123', 'ZL@123', '12345a', 'a12345', '123qwe', 'qwe123']:
    for b in ['', '1', '12', '123', '1234', '12345', '123456', '@', '@123', '@1234', '!', '!@#', '2025', '2024', '2026', '520', '666', '888']:
        cands.add(a + b)
matched = False
for c in cands:
    if bcrypt.checkpw(c.encode(), HASH.encode()):
        print('MATCH:', c)
        matched = True
if not matched:
    print('NO MATCH among', len(cands), 'candidates')
