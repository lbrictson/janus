# User Roles

Users in Janus can have one of two roles.  Admin and User.

## Admin

Admins have full access to every feature and config item in Janus: users, notification channels, inbound webhooks, project
secrets, settings and the [audit log](audit-log.md).  The role does not give default access to all projects, however it does
give permission to edit project permissions and therefore the admin can grant themselves access.

## User

Users have access to the projects they are assigned to.  What they can do in a project depends on the
[permission](user-permissions.md) they were given for it: run its jobs, or run and edit them.  They cannot edit project
permissions, create new projects or access any configuration/admin items.

## Notes

When changing a users role the effect is immediate, no need to log out and back in.