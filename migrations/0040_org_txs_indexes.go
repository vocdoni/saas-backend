package migrations

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func init() {
	AddMigration(40, "org_txs_indexes", upOrgTxsIndexes, downOrgTxsIndexes)
}

// orgTxsTTL is how long a settled org tx record is kept (db.OrgTx.SettledAt).
const orgTxsTTL = 30 * 24 * 60 * 60

// orgTxsIndexNames are the names of the indexes below, for the down migration.
var orgTxsIndexNames = []string{
	"orgAddress_1_nonce_1", "orgAddress_1_state_1", "jobId_1", "questionId_1_state_1", "settledAt_1",
	"state_1_orgAddress_1_nonce_1", "handledAt_1_orgAddress_1_nonce_1", "drainCause_1_orgAddress_1",
}

// upOrgTxsIndexes indexes the org tx ledger. Only one live or mined record may hold a nonce of an
// organization, so a second writer's insert fails; a dead nonce can be recorded again. The last three
// serve the confirmer's polls.
func upOrgTxsIndexes(ctx context.Context, database *mongo.Database) error {
	models := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "orgAddress", Value: 1}, {Key: "nonce", Value: 1}},
			Options: options.Index().SetUnique(true).SetPartialFilterExpression(
				bson.M{"state": bson.M{"$in": bson.A{"live", "mined"}}}),
		},
		{Keys: bson.D{{Key: "orgAddress", Value: 1}, {Key: "state", Value: 1}}},
		{Keys: bson.D{{Key: "jobId", Value: 1}}},
		{Keys: bson.D{{Key: "questionId", Value: 1}, {Key: "state", Value: 1}}},
		{Keys: bson.D{{Key: "settledAt", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(orgTxsTTL)},
		{Keys: bson.D{{Key: "state", Value: 1}, {Key: "orgAddress", Value: 1}, {Key: "nonce", Value: 1}}},
		{Keys: bson.D{{Key: "handledAt", Value: 1}, {Key: "orgAddress", Value: 1}, {Key: "nonce", Value: 1}}},
		{
			Keys:    bson.D{{Key: "drainCause", Value: 1}, {Key: "orgAddress", Value: 1}},
			Options: options.Index().SetPartialFilterExpression(bson.M{"drainCause": true}),
		},
	}
	if _, err := database.Collection("orgTxs").Indexes().CreateMany(ctx, models); err != nil {
		return fmt.Errorf("failed to create orgTxs indexes: %w", err)
	}
	return nil
}

// downOrgTxsIndexes drops those indexes, tolerating them being already gone.
func downOrgTxsIndexes(ctx context.Context, database *mongo.Database) error {
	if err := replaceIndex(ctx, database.Collection("orgTxs"), orgTxsIndexNames, nil); err != nil {
		return fmt.Errorf("failed to drop orgTxs indexes: %w", err)
	}
	return nil
}
