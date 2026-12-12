# نموذج صندوق بريد Worker — بوابة النقل (throwaway)

قرار المالك 2026-12-12: صندوق بريد Cloudflare Worker بحسابه مرشح
نصف النقل، بعد حجب Cloudflare Tunnel بخروج بيئة Muse. هذا وسيط
**مملوك للمالك** ويعدّل قرار «لا وسيط خارجي» جزئيًا؛ المايسترو
يبقى صاحب القرار والسجل، والصندوق نقل وطابور فقط.

## ما بُني

- Worker باسم `muse-bridge-mailbox` على
  `https://muse-bridge-mailbox.noiemany.workers.dev`
  (workers.dev اختير لأنه أنظف: لا DNS جديد ولا مساس بأي خدمة
  قائمة؛ `bridge.art-x-media.com` ما زال محجوزًا لمحاولة النفق).
- D1 باسم `muse-bridge-mailbox` للطابور الدائم. D1 لا KV: نحتاج
  استهلاك دعوة ذريًا وإدخالًا idempotent بمعرف الرسالة وسحبًا
  مرتبًا لغير المُقرّ، وKV باتساقه النهائي لا يعطي هذه الضمانات.
- لا نقطة إدارة ولا سر إداري في الـWorker: الدعوات تُزرع في D1
  مباشرة من جهة المايسترو (هاش SHA-256 فقط)، والعضو يستبدلها مرة
  واحدة برمز عضو يُحفظ هاشه فقط. الهوية والتوقيع وجذر الثقة في
  Task 1B/2، لا هنا.
- النقاط: `GET /healthz`، `POST /join`، `POST /send`،
  `GET /inbox` (غير المُقرّ فقط)، `POST /ack`. فشل المصادقة
  يُرفض 401 ويُسجَّل في `auth_log` بلا أي رمز.

## أدلة حية (2026-12-12، من هذه الجهة عبر HTTPS)

```text
healthz 200
unauth inbox 401 | unauth send 401 | bad token 401
maestro join 200 (token issued) | invite reuse 401
send to absent member-b 200 queued
duplicate send 200 duplicate:true | id conflict 409
member-b join after absence 200
member-b inbox: gate-msg-1 from maestro ("hello while absent")
ack 200 | inbox after ack [] | ack again 200 (idempotent)
reply member-b->maestro 200 | maestro inbox: gate-msg-2
```

عيب وُجد وأُصلح أثناء الاختبار: مقارنة انتهاء الدعوة كانت نصية
بين صيغتي وقت مختلفتين فرفضت انضمامًا صحيحًا؛ صارت مقارنة
`datetime()` في SQL وأعيد النشر والاختبار كاملًا.

حدود صريحة: هذا إثبات نقل عبر وسيط مملوك للمالك من جهة واحدة
(عميلان تجريبيان من هذه الجهة)، لا اتصال حساب ثانٍ حي ولا تصحية
وكيل. رموز اختبار البوابة لم تُحفظ؛ أي انضمام لاحق يحتاج دعوة
جديدة. البوابة المزدوجة تبقى مفتوحة حتى يتصل عميل الحساب الثاني
بالصندوق ويُصحَّى وكيله حيًا.
