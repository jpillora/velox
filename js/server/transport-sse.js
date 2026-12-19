const {Readable} = require("stream");
const SseStream = require("ssestream").default;
const throttle = require("lodash/throttle");

let connectionCount = 0;

module.exports = class EventSourceTransport {
  constructor(req, res) {
    this.connectionId = ++connectionCount;
    this.eventId = 0;
    this.s = new SseStream(req);
    this.req = req;
    this.res = res;
    // ssestream's pipe override forces Transfer-Encoding: identity, which
    // Go HTTP clients reject. Leave framing to the HTTP server.
    res.setHeader("Content-Type", "text/event-stream; charset=utf-8");
    res.setHeader("Cache-Control", "no-cache");
    res.write(":ok\n\n");
    Readable.prototype.pipe.call(this.s, res);
    this.res.on("close", this.cleanup.bind(this));
    this.res.on("end", this.cleanup.bind(this));
    this.waiter = new Promise(waited => (this.waited = waited));
    this.flush = throttle(this.flush.bind(this), 50);
  }

  close() {
    this.req.connection.end();
  }

  wait() {
    return this.waiter;
  }

  cleanup() {
    this.waited();
    this.s.unpipe(this.res);
  }

  writeAs(event, data) {
    return new Promise((resolve, reject) => {
      //attempt write
      this.s.write(
        {
          id: ++this.eventId,
          data: data,
        },
        err => {
          if (err) {
            reject(err);
            return;
          }
          //written!
          if (this.res.getHeader("Content-Encoding")) {
            this.flush();
          }
          resolve();
        }
      );
    });
  }

  async write(data) {
    return this.writeAs("message", data);
  }

  //flush is required for middleware which
  //response buffer data, like gzip. throttled to 50ms.
  flush() {
    if (this.res.flush) {
      this.res.flush();
    }
  }
};
