#!/bin/sh

systemctl daemon-reload

# Define the name of the group to be created
GROUP_NAME="rootless-netman"

# Only remove the group on an actual package removal/purge. On an upgrade,
# postrm is also invoked (as `postrm upgrade <new-version>`) between the old
# package being unpacked over and the new postinst running; deleting the
# group here would wipe its membership and have postinst recreate an empty
# group with no users, even though the package was never removed.
case "$1" in
    remove|purge)
        if getent group "$GROUP_NAME" > /dev/null; then
            groupdel "$GROUP_NAME"
            if [ $? -eq 0 ]; then
                echo "Group '$GROUP_NAME' removed successfully."
            else
                echo "Error: Failed to remove group '$GROUP_NAME'."
                exit 1
            fi
        fi
        ;;
esac

exit 0
