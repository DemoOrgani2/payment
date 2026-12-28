const hooks = require('hooks');

// Setup database connection before Dredd starts testing
hooks.before("/paymentAuth > POST", function(transaction, done) {
    transaction.request.headers['Content-Type'] = 'application/json';
    transaction.request.body = JSON.stringify({
	"amount": 10.00
    });
    done();
});

// Refunds need the refund token and an earlier charge with a reference: covered by refund_test.go.
hooks.before("/paymentRefund > POST", function(transaction, done) {
    transaction.skip = true;
    done();
});
