package migrations

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func init() {
	AddMigration(41, "census_growth_ops", upCensusGrowthOps, downCensusGrowthOps)
}

// upCensusGrowthOps indexes the paid census operations waiting on a checkout: one op per session
// (an op has none until its checkout opens), and gone once expired.
func upCensusGrowthOps(ctx context.Context, database *mongo.Database) error {
	models := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "sessionId", Value: 1}},
			Options: options.Index().SetUnique(true).
				SetPartialFilterExpression(bson.M{"sessionId": bson.M{"$exists": true}}),
		},
		{
			Keys:    bson.D{{Key: "expiresAt", Value: 1}},
			Options: options.Index().SetExpireAfterSeconds(0),
		},
	}
	if _, err := database.Collection("censusGrowthOps").Indexes().CreateMany(ctx, models); err != nil {
		return fmt.Errorf("failed to create censusGrowthOps indexes: %w", err)
	}
	return nil
}

// downCensusGrowthOps drops the collection: nothing else reads it.
func downCensusGrowthOps(ctx context.Context, database *mongo.Database) error {
	if err := database.Collection("censusGrowthOps").Drop(ctx); err != nil {
		return fmt.Errorf("failed to drop censusGrowthOps: %w", err)
	}
	return nil
}
