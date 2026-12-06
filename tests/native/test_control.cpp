#include "photon/control.hpp"
#include "test_harness.hpp"

#include <cmath>
#include <cstdint>
#include <cstdio>
#include <limits>
#include <string>
#include <variant>
#include <vector>

namespace ctrl = photon::ctrl;

namespace {

// serialize writes every field, so parsing and serializing again gives the same
// text only when parse read each field back.
void expectRoundTrip(const ctrl::Message& m) {
    const std::string text = ctrl::serialize(m);
    std::string error;
    const auto back = ctrl::parse(text, &error);
    CHECK(back.has_value());
    if (!back) {
        std::fprintf(stderr, "  parse of %s failed: %s\n", text.c_str(), error.c_str());
        return;
    }
    CHECK(back->index() == m.index());
    CHECK(ctrl::serialize(*back) == text);
}

ctrl::Catalog sampleCatalog() {
    ctrl::Catalog cat;
    cat.sha = "3f9a0c";
    cat.buses = {"CarCAN", "DAqCAN"};

    ctrl::CatalogSignal s0;
    s0.index = 17;
    s0.name = "CellSumVoltage";
    s0.unit = "V";
    s0.min = 0.0;
    s0.max = 655.35;
    s0.integer = false;
    s0.mux = -1;
    s0.periodMs = 100.0;

    ctrl::CatalogSignal s1;
    s1.index = 18;
    s1.name = "PageValue";
    s1.unit = "";
    s1.min = -40.0;
    s1.max = -0.125;
    s1.integer = true;
    s1.mux = 3;
    s1.periodMs = 0.0;

    ctrl::CatalogMessage a;
    a.id = 1234;
    a.name = "BPSPackData";
    a.bus = 0;
    a.signals = {s0, s1};

    ctrl::CatalogSignal s2;
    s2.index = 19;
    s2.name = "Temp";
    s2.unit = "degC";
    s2.min = -55.5;
    s2.max = 125.25;
    s2.integer = false;
    s2.mux = -1;
    s2.periodMs = 0.0;

    ctrl::CatalogMessage b;
    b.id = 0x7ff;
    b.name = "Status";
    b.bus = 1;
    b.signals = {s2};

    cat.messages = {a, b};
    return cat;
}

ctrl::Runs sampleRuns() {
    ctrl::Run first;
    first.id = "run-1";
    first.label = "Test drive";
    first.source = "pcan";
    first.device = "dev-a";
    first.dbcSha = "abc";
    first.startMs = 1'800'000'000'000;
    first.endMs = 1'800'000'600'000;
    first.rev = 0;
    first.live = false;
    first.coverage = 0.25;

    ctrl::Run second;
    second.id = "run-2";
    second.label = "";
    second.source = "live";
    second.device = "";
    second.dbcSha = "";
    second.startMs = 1'800'001'000'000;
    second.endMs = 1'800'001'500'000;
    second.rev = 7;
    second.live = true;

    ctrl::Runs runs;
    runs.runs = {first, second};
    return runs;
}

ctrl::HelloAck sampleHelloAck() {
    ctrl::HelloAck ack;
    ack.protocol = 2;
    ack.server = "photon-server";
    ack.user = "test-user";
    ack.serverTimeNs = 1'800'000'000'123'456'789;
    ack.catalogSha = "3f9a0c";
    ack.liveRun = "run-2";
    ack.levels = {0, 10, 100, 1000, 10000, 60000, 600000};
    ack.features = {"catalog", "live", "runs", "tiles"};
    return ack;
}

void testRoundTripEveryAlternative() {
    ctrl::Hello withToken;
    withToken.client = "test-client";
    withToken.token = "secret";
    expectRoundTrip(withToken);

    ctrl::Hello noToken;
    noToken.client = "test-client";
    expectRoundTrip(noToken);

    ctrl::Hello acks;
    acks.client = "test-client";
    acks.acks = true;
    expectRoundTrip(acks);

    ctrl::Ack ack;
    ack.seq = 4'000'000'000u;
    expectRoundTrip(ack);

    ctrl::LiveRate thinned;
    thinned.intervalMs = 40;
    expectRoundTrip(thinned);
    ctrl::LiveRate paused;
    paused.intervalMs = 1000;
    paused.paused = true;
    expectRoundTrip(paused);

    expectRoundTrip(sampleHelloAck());
    expectRoundTrip(sampleCatalog());

    ctrl::Subscribe none;
    expectRoundTrip(none);
    ctrl::Subscribe several;
    several.signals = {3, 17, 18, 19};
    expectRoundTrip(several);

    expectRoundTrip(ctrl::RunsList{});
    expectRoundTrip(sampleRuns());

    ctrl::TileRequest request;
    request.qid = 5;
    request.run = "run-1";
    request.signal = 17;
    request.level = 2;
    request.index = -3;
    expectRoundTrip(request);

    ctrl::TileCancel cancel;
    cancel.qid = 5;
    expectRoundTrip(cancel);

    ctrl::TileError tileError;
    tileError.qid = 5;
    tileError.message = "history is off";
    expectRoundTrip(tileError);

    ctrl::VideoSubscribe videoSubscribe;
    videoSubscribe.mode = "replay";
    videoSubscribe.fromMs = 1'800'000'000'000;
    expectRoundTrip(videoSubscribe);

    ctrl::VideoSeek seek;
    seek.qid = 6;
    seek.tMs = 1'800'000'500'000;
    expectRoundTrip(seek);

    ctrl::VideoStatus status;
    status.mode = "replay";
    status.tMs = 1'800'000'500'123;
    status.clock = "frame";
    expectRoundTrip(status);

    ctrl::Ping ping;
    ping.tMs = 1'700'000'000'000;
    expectRoundTrip(ping);

    expectRoundTrip(ctrl::Pong{});

    expectRoundTrip(ctrl::ExportTicketRequest{});
    ctrl::ExportTicket ticket;
    ticket.ticket = "0123456789abcdef0123456789abcdef";
    ticket.ttlMs = 60000;
    expectRoundTrip(ticket);

    ctrl::Error error;
    error.code = "protocol";
    error.message = "protocol 2 required";
    expectRoundTrip(error);

    ctrl::Error escaped;
    escaped.code = "bad_json";
    escaped.message = "quote \" backslash \\ tab\tnewline\n";
    expectRoundTrip(escaped);
}

void testExactJsonText() {
    ctrl::Hello hello;
    hello.client = "c";
    CHECK(ctrl::serialize(hello) == R"({"acks":false,"client":"c","protocol":2,"token":"","type":"hello"})");
    hello.acks = true;
    CHECK(ctrl::serialize(hello) == R"({"acks":true,"client":"c","protocol":2,"token":"","type":"hello"})");
    CHECK(ctrl::serialize(ctrl::Ack{7}) == R"({"seq":7,"type":"ack"})");
    CHECK(ctrl::serialize(ctrl::Subscribe{}) == R"({"signals":[],"type":"subscribe"})");
    CHECK(ctrl::serialize(ctrl::RunsList{}) == R"({"type":"runs_list"})");
    CHECK(ctrl::serialize(ctrl::ExportTicketRequest{}) == R"({"type":"export_ticket_request"})");
    CHECK(ctrl::serialize(ctrl::Runs{}) == R"({"runs":[],"type":"runs"})");

    ctrl::Ping ping;
    ping.tMs = 5;
    CHECK(ctrl::serialize(ping) == R"({"t_ms":5,"type":"ping"})");

    ctrl::TileCancel cancel;
    cancel.qid = 7;
    CHECK(ctrl::serialize(cancel) == R"({"qid":7,"type":"tile_cancel"})");

    CHECK(ctrl::serialize(ctrl::Catalog{}) == R"({"buses":[],"messages":[],"sha":"","type":"catalog"})");

    ctrl::HelloAck bare;
    const std::string bareText = ctrl::serialize(bare);
    CHECK(bareText.find(R"("features":[])") != std::string::npos);
    CHECK(bareText.find(R"("levels":[])") != std::string::npos);
}

void testCatalogFields() {
    const auto back = ctrl::parse(ctrl::serialize(sampleCatalog()));
    CHECK(back.has_value());
    if (!back) {
        return;
    }
    const auto* cat = std::get_if<ctrl::Catalog>(&*back);
    CHECK(cat != nullptr);
    if (!cat) {
        return;
    }
    CHECK(cat->sha == "3f9a0c");
    CHECK(cat->buses.size() == 2);
    CHECK(cat->messages.size() == 2);
    CHECK(cat->messages[0].id == 1234);
    CHECK(cat->messages[0].bus == 0);
    CHECK(cat->messages[0].signals.size() == 2);
    CHECK(cat->messages[0].signals[0].index == 17);
    CHECK(cat->messages[0].signals[0].max == 655.35);
    CHECK(cat->messages[0].signals[0].periodMs == 100.0);
    CHECK(cat->messages[0].signals[0].mux == -1);
    CHECK(!cat->messages[0].signals[0].integer);
    CHECK(cat->messages[0].signals[1].mux == 3);
    CHECK(cat->messages[0].signals[1].integer);
    CHECK(cat->messages[0].signals[1].min == -40.0);
    CHECK(cat->messages[0].signals[1].max == -0.125);
    CHECK(cat->messages[1].bus == 1);
    CHECK(cat->messages[1].signals[0].min == -55.5);
    CHECK(cat->messages[1].signals[0].max == 125.25);
}

void testRunsFields() {
    const auto back = ctrl::parse(ctrl::serialize(sampleRuns()));
    CHECK(back.has_value());
    if (!back) {
        return;
    }
    const auto* runs = std::get_if<ctrl::Runs>(&*back);
    CHECK(runs != nullptr);
    if (!runs) {
        return;
    }
    CHECK(runs->runs.size() == 2);
    CHECK(runs->runs[0].rev == 0);
    CHECK(!runs->runs[0].live);
    CHECK(runs->runs[0].startMs == 1'800'000'000'000);
    CHECK(runs->runs[0].coverage == 0.25);
    CHECK(runs->runs[1].coverage == 0.0);  // left out for the live run
    CHECK(runs->runs[1].rev == 7);
    CHECK(runs->runs[1].live);
    CHECK(runs->runs[1].endMs == 1'800'001'500'000);
    CHECK(runs->runs[1].dbcSha.empty());
}

void testHelloAckServerTime() {
    // server_time_ns is a JSON number read through a double. At 1.8e18 the spacing
    // of doubles is 256 ns, so the value comes back within 256 ns, not exactly.
    const ctrl::HelloAck sent = sampleHelloAck();
    const auto back = ctrl::parse(ctrl::serialize(sent));
    CHECK(back.has_value());
    if (!back) {
        return;
    }
    const auto* ack = std::get_if<ctrl::HelloAck>(&*back);
    CHECK(ack != nullptr);
    if (!ack) {
        return;
    }
    const std::int64_t diff = ack->serverTimeNs - sent.serverTimeNs;
    CHECK(diff <= 256 && diff >= -256);
    CHECK(ack->levels == sent.levels);
    CHECK(ack->levels.size() == 7);
    CHECK(ack->features.size() == 4);
    CHECK(ack->protocol == 2);
}

void testNonFiniteDoublesWrittenAsZero() {
    ctrl::CatalogSignal sig;
    sig.min = std::numeric_limits<double>::quiet_NaN();
    sig.max = std::numeric_limits<double>::infinity();
    ctrl::CatalogMessage msg;
    msg.signals = {sig};
    ctrl::Catalog cat;
    cat.messages = {msg};
    const std::string text = ctrl::serialize(cat);
    CHECK(text.find(R"("max":0,)") != std::string::npos);
    CHECK(text.find(R"("min":0,)") != std::string::npos);
    const auto back = ctrl::parse(text);
    CHECK(back.has_value());
}

void testParseServerText() {
    // Copied from the server's encoders: tiles.go, hub.go and catalog.go.
    const auto runs = ctrl::parse(R"({"type":"runs","runs":[]})");
    CHECK(runs.has_value());
    if (runs) {
        const auto* r = std::get_if<ctrl::Runs>(&*runs);
        CHECK(r != nullptr && r->runs.empty());
    }

    // Features missing: an empty list, not an error.
    const auto ack = ctrl::parse(
        R"({"type":"hello_ack","protocol":2,"server":"photon-server","user":"test-user",)"
        R"("server_time_ns":1800000000123456768,"catalog_sha":"","live_run":"",)"
        R"("levels":[0,10,100,1000,10000,60000,600000]})");
    CHECK(ack.has_value());
    if (ack) {
        const auto* a = std::get_if<ctrl::HelloAck>(&*ack);
        CHECK(a != nullptr);
        if (a) {
            CHECK(a->features.empty());
            CHECK(a->levels.size() == 7);
            CHECK(a->levels[6] == 600000);
        }
    }

    const auto cat = ctrl::parse(R"({"type":"catalog","sha":"","buses":[],"messages":[]})");
    CHECK(cat.has_value());
    if (cat) {
        const auto* c = std::get_if<ctrl::Catalog>(&*cat);
        CHECK(c != nullptr && c->sha.empty() && c->messages.empty());
    }

    const auto tileError = ctrl::parse(R"({"type":"tile_error","qid":4,"message":"history is off"})");
    CHECK(tileError.has_value());
    if (tileError) {
        const auto* e = std::get_if<ctrl::TileError>(&*tileError);
        CHECK(e != nullptr && e->qid == 4 && e->message == "history is off");
    }

    const auto error = ctrl::parse(R"({"type":"error","code":"protocol","message":"protocol 2 required"})");
    CHECK(error.has_value());
    if (error) {
        const auto* e = std::get_if<ctrl::Error>(&*error);
        CHECK(e != nullptr && e->code == "protocol");
    }

    const auto pong = ctrl::parse(R"({"type":"pong","t_ms":1700000000000})");
    CHECK(pong.has_value());
    if (pong) {
        const auto* p = std::get_if<ctrl::Pong>(&*pong);
        CHECK(p != nullptr && p->tMs == 1'700'000'000'000);
    }
}

void testParseDefaults() {
    const auto ping = ctrl::parse(R"({"type":"ping"})");
    CHECK(ping.has_value());
    if (ping) {
        const auto* p = std::get_if<ctrl::Ping>(&*ping);
        CHECK(p != nullptr && p->tMs == 0);
    }

    // Unknown fields are ignored. A fraction in an integer field is cut toward zero.
    const auto extra = ctrl::parse(R"({"type":"pong","t_ms":2.9,"extra":[[[]]]})");
    CHECK(extra.has_value());
    if (extra) {
        const auto* p = std::get_if<ctrl::Pong>(&*extra);
        CHECK(p != nullptr && p->tMs == 2);
    }

    const auto noToken = ctrl::parse(R"({"type":"hello","client":"c"})");
    CHECK(noToken.has_value());
    if (noToken) {
        const auto* h = std::get_if<ctrl::Hello>(&*noToken);
        CHECK(h != nullptr && h->client == "c" && h->token.empty());
    }
}

void testParseRejectsBadInput() {
    std::string error;
    CHECK(!ctrl::parse("", &error).has_value());
    CHECK(!error.empty());
    CHECK(!ctrl::parse("[]").has_value());
    CHECK(!ctrl::parse("null").has_value());
    CHECK(!ctrl::parse("not json").has_value());
    CHECK(!ctrl::parse("{}").has_value());
    CHECK(!ctrl::parse(R"({"type":5})").has_value());
    CHECK(!ctrl::parse(R"({"type":"nope"})").has_value());
    CHECK(!ctrl::parse(R"({"type":"subscribe","signals":"x"})").has_value());
    CHECK(!ctrl::parse(R"({"type":"subscribe","signals":[1,"a"]})").has_value());
    CHECK(!ctrl::parse(R"({"type":"subscribe","signals":[-1]})").has_value());
    CHECK(!ctrl::parse(R"({"type":"tile_request","qid":4294967296})").has_value());
    CHECK(!ctrl::parse(R"({"type":"hello_ack","protocol":"2"})").has_value());
    CHECK(!ctrl::parse(R"({"type":"runs","runs":[1]})").has_value());
    CHECK(!ctrl::parse(R"({"type":"runs","runs":[{"rev":"x"}]})").has_value());
    CHECK(!ctrl::parse(R"({"type":"hello","token":null})").has_value());
    CHECK(!ctrl::parse(R"({"type":"catalog","messages":[1]})").has_value());
    CHECK(!ctrl::parse(R"({"type":"catalog","messages":[{"id":1,"signals":[{"integer":1}]}]})").has_value());
    CHECK(!ctrl::parse(R"({"type":"ping","t_ms":1e400})").has_value());
    CHECK(!ctrl::parse(R"({"type":"ping","t_ms":9223372036854775807})").has_value());
}

void testParseDeepNesting() {
    const std::string deepArrays = "{\"type\":\"ping\",\"x\":" + std::string(100000, '[') +
                                   std::string(100000, ']') + "}";
    CHECK(!ctrl::parse(deepArrays).has_value());
    CHECK(!ctrl::parse(std::string(100000, '[')).has_value());

    const auto shallow = ctrl::parse(R"({"type":"ping","t_ms":3,"x":[[[[[[[[[[1]]]]]]]]]]})");
    CHECK(shallow.has_value());

    // Brackets inside a string do not count toward the depth.
    const auto inString = ctrl::parse(R"({"type":"ping","t_ms":4,"s":")" + std::string(200, '[') + R"("})");
    CHECK(inString.has_value());
    const auto escaped = ctrl::parse(R"({"type":"ping","t_ms":5,"s":"\"[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[\""})");
    CHECK(escaped.has_value());
}

// video_status carries an optional qid (after a video_seek) and an optional gap.
void testVideoStatusGap() {
    ctrl::VideoStatus withGap;
    withGap.mode = "replay";
    withGap.tMs = 3;
    withGap.clock = "frame";
    withGap.qid = 0x40000001u;
    withGap.gap = ctrl::VideoGap{1, 2, "none"};
    CHECK(ctrl::serialize(withGap) ==
          R"({"clock":"frame","gap":{"from_ms":1,"reason":"none","to_ms":2},"mode":"replay","qid":1073741825,"t_ms":3,"type":"video_status"})");
    expectRoundTrip(withGap);

    // A plain status has neither field, so the text is the same as before the gap existed.
    ctrl::VideoStatus plain;
    plain.mode = "live";
    plain.clock = "receive";
    CHECK(ctrl::serialize(plain) == R"({"clock":"receive","mode":"live","t_ms":0,"type":"video_status"})");

    const auto stale = ctrl::parse(
        R"({"type":"video_status","mode":"live","t_ms":5,"clock":"receive","gap":{"from_ms":100,"to_ms":0,"reason":"stale"}})");
    CHECK(stale.has_value());
    if (stale) {
        const auto& st = std::get<ctrl::VideoStatus>(*stale);
        CHECK(st.gap.has_value());
        CHECK(st.gap && st.gap->reason == "stale");
        CHECK(st.gap && st.gap->fromMs == 100 && st.gap->toMs == 0);
        CHECK(!st.qid.has_value());
    }

    const auto archived = ctrl::parse(
        R"({"type":"video_status","mode":"replay","t_ms":5,"clock":"ntp","qid":7,"gap":{"from_ms":1,"to_ms":9,"reason":"archived"}})");
    CHECK(archived.has_value());
    if (archived) {
        const auto& st = std::get<ctrl::VideoStatus>(*archived);
        CHECK(st.qid.has_value() && *st.qid == 7u);
        CHECK(st.gap && st.gap->reason == "archived");
    }

    CHECK(!ctrl::parse(R"({"type":"video_status","mode":"live","t_ms":5,"clock":"x","gap":5})").has_value());
    CHECK(!ctrl::parse(R"({"type":"video_status","mode":"live","t_ms":5,"clock":"x","gap":{"from_ms":"a"}})")
               .has_value());
    CHECK(!ctrl::parse(R"({"type":"video_status","mode":"live","t_ms":5,"clock":"x","qid":-1})").has_value());
}

// live_rate as the server sends it, and the defaults when fields are missing.
void testLiveRateFromServer() {
    const auto rate = ctrl::parse(R"({"type":"live_rate","interval_ms":80,"paused":false})");
    CHECK(rate.has_value());
    if (rate) {
        const auto* r = std::get_if<ctrl::LiveRate>(&*rate);
        CHECK(r != nullptr && r->intervalMs == 80 && !r->paused);
    }
    const auto bare = ctrl::parse(R"({"type":"live_rate"})");
    CHECK(bare.has_value());
    if (bare) {
        const auto* r = std::get_if<ctrl::LiveRate>(&*bare);
        CHECK(r != nullptr && r->intervalMs == 0 && !r->paused);
    }
    CHECK(!ctrl::parse(R"({"type":"live_rate","paused":1})").has_value());
    CHECK(!ctrl::parse(R"({"type":"ack","seq":-1})").has_value());
}

}  // namespace

void runControlTests() {
    testRoundTripEveryAlternative();
    testExactJsonText();
    testCatalogFields();
    testRunsFields();
    testHelloAckServerTime();
    testNonFiniteDoublesWrittenAsZero();
    testParseServerText();
    testParseDefaults();
    testParseRejectsBadInput();
    testParseDeepNesting();
    testVideoStatusGap();
    testLiveRateFromServer();
}
