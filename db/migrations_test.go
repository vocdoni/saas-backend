package db

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/migrations"
	"github.com/vocdoni/saas-backend/test"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.vocdoni.io/dvote/log"
)

// migrationByVersion returns the registered migration for the given version, so a test can drive
// its Up/Down directly against the current test database state.
func migrationByVersion(c *qt.C, version int) migrations.Migration {
	mig, ok := migrations.AsMap()[version]
	c.Assert(ok, qt.IsTrue)
	return mig
}

func TestMigrations(t *testing.T) {
	c := qt.New(t)

	log.Init("debug", "stdout", nil)
	testDBName := test.RandomDatabaseName()

	{
		testDB, err := New(mongoURI, testDBName)
		if err != nil {
			panic(fmt.Sprintf("failed to create new MongoDB connection: %v", err))
		}

		org := &Organization{
			Address:   testOrgAddress,
			CreatedAt: time.Now(),
			Website:   "testorg.com",
		}
		err = testDB.SetOrganization(org)
		c.Assert(err, qt.IsNil)

		orgFromDB, err := testDB.Organization(testOrgAddress)
		c.Assert(err, qt.IsNil)
		c.Assert(orgFromDB.Website, qt.Equals, "testorg.com")

		testDB.Close()
	}

	t.Run("UpAndDown", func(*testing.T) {
		// now apply a migration
		migs := migrations.SortedByVersionAsc()
		lastVersion := migs[len(migs)-1].Version
		migrations.AddMigration(lastVersion+1, "test_migration", upRenameWebsiteField, downRenameWebsiteField)
		defer migrations.DelMigration(lastVersion + 1) // to avoid affecting other tests

		testDB, err := New(mongoURI, testDBName)
		if err != nil {
			panic(fmt.Sprintf("failed to create new MongoDB connection: %v", err))
		}
		orgFromDB, err := testDB.Organization(testOrgAddress)
		c.Assert(err, qt.IsNil)
		c.Assert(orgFromDB.Website, qt.Equals, "") // now old struct doesn't match anymore

		orgFromNewDB, err := testDB.newFetchOrganizationFromDB(context.TODO(), testOrgAddress)
		c.Assert(err, qt.IsNil)
		c.Assert(orgFromNewDB.WebsiteURL, qt.Equals, "testorg.com")

		// now roll back migration
		err = testDB.RunMigrationsDown(1)
		c.Assert(err, qt.IsNil)
		orgFromDB, err = testDB.Organization(testOrgAddress)
		c.Assert(err, qt.IsNil)
		c.Assert(orgFromDB.Website, qt.Equals, "testorg.com")

		testDB.Close()
	})

	t.Run("AllDownAndUp", func(*testing.T) {
		{
			testDB, err := New(mongoURI, testDBName)
			if err != nil {
				panic(fmt.Sprintf("failed to create new MongoDB connection: %v", err))
			}

			err = testDB.RunMigrationsDown(len(migrations.SortedByVersionAsc()))
			c.Assert(err, qt.IsNil)

			testDB.Close()
		}
		{
			c.Log("now open DB again, and all migrations should run again")
			testDB, err := New(mongoURI, testDBName)
			if err != nil {
				panic(fmt.Sprintf("failed to create new MongoDB connection: %v", err))
			}

			testDB.Close()
		}
	})
}

func upRenameWebsiteField(ctx context.Context, database *mongo.Database) error {
	organizations := database.Collection("organizations")

	// Check if websiteUrl field already exists (idempotency check)
	count, err := organizations.CountDocuments(ctx, bson.M{"websiteUrl": bson.M{"$exists": true}})
	if err != nil {
		return fmt.Errorf("failed to check for existing websiteUrl field: %w", err)
	}

	// If websiteUrl field already exists, migration has already been applied
	if count > 0 {
		return nil
	}

	// Rename website field to websiteUrl in all documents
	_, err = organizations.UpdateMany(ctx,
		bson.M{"website": bson.M{"$exists": true}},
		bson.M{"$rename": bson.M{"website": "websiteUrl"}},
	)
	if err != nil {
		return fmt.Errorf("failed to rename website field to websiteUrl: %w", err)
	}

	return nil
}

func downRenameWebsiteField(ctx context.Context, database *mongo.Database) error {
	organizations := database.Collection("organizations")

	// Check if website field already exists (idempotency check)
	count, err := organizations.CountDocuments(ctx, bson.M{"website": bson.M{"$exists": true}})
	if err != nil {
		return fmt.Errorf("failed to check for existing website field: %w", err)
	}

	// If website field already exists, rollback has already been applied
	if count > 0 {
		return nil
	}

	// Rename websiteUrl field back to website in all documents
	_, err = organizations.UpdateMany(ctx,
		bson.M{"websiteUrl": bson.M{"$exists": true}},
		bson.M{"$rename": bson.M{"websiteUrl": "website"}},
	)
	if err != nil {
		return fmt.Errorf("failed to rename websiteUrl field back to website: %w", err)
	}

	return nil
}

type newOrganization struct {
	Address    common.Address `json:"address" bson:"_id"` // common.Address is serialized as bytes in the db
	WebsiteURL string         `json:"websiteUrl" bson:"websiteUrl"`
}

func (ms *MongoStorage) newFetchOrganizationFromDB(ctx context.Context, address common.Address) (*newOrganization, error) {
	// find the organization in the database by its address
	filter := bson.M{"_id": address}
	result := ms.organizations.FindOne(ctx, filter)
	org := &newOrganization{}
	if err := result.Decode(org); err != nil {
		// if the organization doesn't exist return a specific error
		if err == mongo.ErrNoDocuments {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return org, nil
}

func noopMigration(context.Context, *mongo.Database) error { return nil }

// newCompatTestDB opens a fresh database with every registered migration applied.
func newCompatTestDB(c *qt.C) *MongoStorage {
	ms, err := New(mongoURI, test.RandomDatabaseName())
	c.Assert(err, qt.IsNil)
	c.Cleanup(ms.Close)
	return ms
}

// storedSchemaCompat reads the database's compat version, failing when none is recorded.
func storedSchemaCompat(c *qt.C, ms *MongoStorage) int {
	var doc schemaCompat
	c.Assert(ms.migrations.FindOne(context.Background(), bson.M{"_id": schemaCompatID}).Decode(&doc), qt.IsNil)
	return doc.Compat
}

// TestSchemaCompat runs a binary on databases a newer one migrated, by registering the newer
// migration, opening the database, and deregistering it again before reopening.
func TestSchemaCompat(t *testing.T) {
	c := qt.New(t)
	migs := migrations.SortedByVersionAsc()
	last := migs[len(migs)-1].Version
	newer := last + 1
	ownCompat := migrations.CompatVersion(last)

	c.Run("FreshDB", func(c *qt.C) {
		ms := newCompatTestDB(c)
		c.Assert(storedSchemaCompat(c, ms), qt.Equals, ownCompat)
	})

	c.Run("ExistingDBWithoutCompat", func(c *qt.C) {
		ms := newCompatTestDB(c)
		_, err := ms.migrations.DeleteOne(context.Background(), bson.M{"_id": schemaCompatID})
		c.Assert(err, qt.IsNil)

		reopened, err := New(mongoURI, ms.database)
		c.Assert(err, qt.IsNil)
		reopened.Close()
	})

	c.Run("NewerAdditiveMigration", func(c *qt.C) {
		migrations.AddMigration(newer, "test_additive", noopMigration, noopMigration)
		ms := newCompatTestDB(c)
		migrations.DelMigration(newer)
		c.Assert(storedSchemaCompat(c, ms), qt.Equals, ownCompat)

		reopened, err := New(mongoURI, ms.database)
		c.Assert(err, qt.IsNil)
		reopened.Close()
	})

	c.Run("NewerBreakingMigration", func(c *qt.C) {
		migrations.AddBreakingMigration(newer, "test_breaking", noopMigration, noopMigration)
		ms := newCompatTestDB(c)
		migrations.DelMigration(newer)
		c.Assert(storedSchemaCompat(c, ms), qt.Equals, newer)

		_, err := New(mongoURI, ms.database)
		c.Assert(errors.Is(err, ErrIncompatibleSchema), qt.IsTrue, qt.Commentf("%v", err))
		c.Assert(err, qt.ErrorMatches, fmt.Sprintf(".*compat version %d .* up to %d", newer, ownCompat))
	})

	c.Run("DownLowersCompat", func(c *qt.C) {
		migrations.AddBreakingMigration(newer, "test_breaking", noopMigration, noopMigration)
		defer migrations.DelMigration(newer)
		ms := newCompatTestDB(c)
		c.Assert(storedSchemaCompat(c, ms), qt.Equals, newer)

		c.Assert(ms.RunMigrationsDown(1), qt.IsNil)
		c.Assert(storedSchemaCompat(c, ms), qt.Equals, ownCompat)
	})
}
